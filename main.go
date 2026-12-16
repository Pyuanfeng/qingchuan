package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v3/disk"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var page []byte

const lifetime = 72 * 60 * 60
const reserve = 5 << 30

var validPIN = regexp.MustCompile(`^([0-9]{4}|[0-9]{6})$`)

type service struct {
	db       *sql.DB
	dir      string
	auth     sync.Mutex
	salt     string
	digest   []byte
	sessions map[string]int64
	failures int
	blocked  time.Time
	upload   sync.Mutex
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8787", "HTTP 监听地址")
	data := flag.String("data", "data", "数据目录")
	flag.Parse()
	dir, err := filepath.Abs(*data)
	if err != nil {
		log.Fatal(err)
	}
	s := &service{dir: filepath.Join(dir, "files"), sessions: make(map[string]int64)}
	if err = os.MkdirAll(s.dir, 0700); err != nil {
		log.Fatal(err)
	}
	s.db, err = sql.Open("sqlite", filepath.Join(dir, "qingchuan.db"))
	if err != nil {
		log.Fatal(err)
	}
	s.db.SetMaxOpenConns(1)
	_, err = s.db.Exec(`PRAGMA busy_timeout=5000;
 CREATE TABLE IF NOT EXISTS account (id INTEGER PRIMARY KEY CHECK(id=1),salt TEXT,digest BLOB);
 CREATE TABLE IF NOT EXISTS items (
 id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, private INTEGER NOT NULL,
 token TEXT UNIQUE, size INTEGER NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS space_time ON items(private,id);
 CREATE INDEX IF NOT EXISTS deadlines ON items(expires) WHERE expires>0;`)
	if err != nil {
		log.Fatal(err)
	}
	if pin := os.Getenv("QINGCHUAN_PIN"); pin != "" {
		if !validPIN.MatchString(pin) {
			log.Fatal("QINGCHUAN_PIN 仅支持 4 位或 6 位数字")
		}
		s.salt = rand.Text()
		s.digest = hashPIN(pin, s.salt)
	} else {
		err = s.db.QueryRow("SELECT salt,digest FROM account").Scan(&s.salt, &s.digest)
		if errors.Is(err, sql.ErrNoRows) {
			host, _, _ := net.SplitHostPort(*listen)
			if !net.ParseIP(host).IsLoopback() {
				log.Fatal("请先在本机设置 PIN，或设置 QINGCHUAN_PIN")
			}
		} else if err != nil {
			log.Fatal(err)
		}
	}
	s.clean()
	go func() {
		for range time.Tick(10 * time.Minute) {
			s.clean()
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("POST /api/session", s.login)
	mux.HandleFunc("DELETE /api/session", s.logout)
	mux.HandleFunc("GET /api/items", s.list)
	mux.HandleFunc("GET /api/items/{id}", s.note)
	mux.HandleFunc("GET /preview/{id}", s.file)
	mux.HandleFunc("GET /d/{token}", s.file)
	mux.HandleFunc("POST /api/items", s.create)
	mux.HandleFunc("PATCH /api/items/{id}", s.update)
	mux.HandleFunc("DELETE /api/items/{id}", s.remove)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("X-Qingchuan") != "1" {
			http.Error(w, "无效请求", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	log.Printf("轻传 http://%s  数据目录 %s", *listen, dir)
	log.Fatal(server.ListenAndServe())
}

func hashPIN(pin, salt string) []byte {
	key, err := pbkdf2.Key(sha256.New, pin, []byte(salt), 600000, 32)
	if err != nil {
		panic(err)
	}
	return key
}

func (s *service) session(r *http.Request) int64 {
	cookie, err := r.Cookie("qc_session")
	if err != nil {
		return 0
	}
	s.auth.Lock()
	defer s.auth.Unlock()
	until := s.sessions[cookie.Value]
	if until <= time.Now().Unix() {
		return 0
	}
	return until
}

func (s *service) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PIN   string
		Setup bool
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 256)).Decode(&in) != nil || !validPIN.MatchString(in.PIN) {
		http.Error(w, "请输入 4 位或 6 位数字", 400)
		return
	}
	s.auth.Lock()
	defer s.auth.Unlock()
	if time.Now().Before(s.blocked) {
		http.Error(w, "尝试次数过多，请稍后再试", 429)
		return
	}
	if s.digest == nil {
		host, _, _ := net.SplitHostPort(r.Host)
		if !in.Setup || (host != "localhost" && !net.ParseIP(host).IsLoopback()) || r.Header.Get("X-Forwarded-For") != "" {
			http.Error(w, "请在本机完成 PIN 初始化", 403)
			return
		}
		salt := rand.Text()
		digest := hashPIN(in.PIN, salt)
		if _, err := s.db.Exec("INSERT INTO account VALUES(1,?,?)", salt, digest); failed(w, err) {
			return
		}
		s.salt, s.digest = salt, digest
	} else if subtle.ConstantTimeCompare(hashPIN(in.PIN, s.salt), s.digest) != 1 {
		s.failures++
		if s.failures >= 5 {
			s.blocked = time.Now().Add(time.Minute)
			s.failures = 0
		}
		http.Error(w, "PIN 码不正确，请重新输入", 401)
		return
	}
	s.failures = 0
	key := rand.Text()
	until := time.Now().Add(7 * 24 * time.Hour)
	s.sessions[key] = until.Unix()
	http.SetCookie(w, &http.Cookie{Name: "qc_session", Value: key, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", Expires: until})
	respond(w, until.Unix())
}

func (s *service) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("qc_session"); err == nil {
		s.auth.Lock()
		delete(s.sessions, cookie.Value)
		s.auth.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "qc_session", Path: "/", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(204)
}

func failed(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "内容不存在或已过期", 404)
		return true
	}
	log.Print(err)
	http.Error(w, "无法完成操作，请检查存储空间和服务日志", 500)
	return true
}

func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func (s *service) free() (int64, error) {
	info, err := disk.Usage(s.dir)
	if err != nil {
		return 0, err
	}
	return max(0, int64(info.Free)-reserve), nil
}

const live = "(expires=0 OR expires>unixepoch())"

type item struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Token   string `json:"token,omitempty"`
	Size    int64  `json:"size"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
}

func (s *service) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	until := s.session(r)
	private := q.Get("private") == "true"
	if private && until == 0 {
		http.Error(w, "请先解锁", 401)
		return
	}
	s.auth.Lock()
	setup := s.digest == nil
	s.auth.Unlock()
	result := map[string]any{"session": until, "setup": setup, "now": time.Now().Unix()}
	if until > 0 {
		free, err := s.free()
		if failed(w, err) {
			return
		}
		var used int64
		if failed(w, s.db.QueryRow("SELECT coalesce(sum(size),0) FROM items WHERE "+live).Scan(&used)) {
			return
		}
		result["free"], result["used"] = free, used
	}
	filter := " WHERE private=? AND " + live
	args := []any{private}
	switch q.Get("type") {
	case "file":
		filter += " AND token IS NOT NULL"
	case "text":
		filter += " AND token IS NULL"
	case "keep":
		filter += " AND expires=0"
	}
	if term := strings.TrimSpace(q.Get("q")); term != "" {
		filter += " AND instr(lower(name),lower(?))>0"
		args = append(args, term)
	}
	var total int
	if failed(w, s.db.QueryRow("SELECT count(*) FROM items"+filter, args...).Scan(&total)) {
		return
	}
	result["total"] = total
	order := " DESC"
	if q.Get("order") == "asc" {
		order = " ASC"
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	rows, err := s.db.Query(`SELECT id,CASE WHEN token IS NULL THEN substr(name,1,120) ELSE name END,coalesce(token,''),CASE WHEN token IS NULL THEN length(name) ELSE size END,created,expires FROM items`+filter+" ORDER BY id"+order+" LIMIT 30 OFFSET ?", append(args, offset)...)
	if failed(w, err) {
		return
	}
	defer rows.Close()
	items := []item{}
	for rows.Next() {
		var i item
		if failed(w, rows.Scan(&i.ID, &i.Name, &i.Token, &i.Size, &i.Created, &i.Expires)) {
			return
		}
		items = append(items, i)
	}
	if failed(w, rows.Err()) {
		return
	}
	result["items"] = items
	respond(w, result)
}

func (s *service) note(w http.ResponseWriter, r *http.Request) {
	var text string
	err := s.db.QueryRow("SELECT name FROM items WHERE id=? AND token IS NULL AND (private=0 OR ?) AND "+live, r.PathValue("id"), s.session(r) > 0).Scan(&text)
	if !failed(w, err) {
		respond(w, text)
	}
}

var previews = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".ogv": "video/ogg",
}

func (s *service) file(w http.ResponseWriter, r *http.Request) {
	var token, name string
	var row *sql.Row
	preview := r.PathValue("id") != ""
	if preview {
		row = s.db.QueryRow("SELECT token,name FROM items WHERE id=? AND token IS NOT NULL AND (private=0 OR ?) AND "+live, r.PathValue("id"), s.session(r) > 0)
	} else {
		row = s.db.QueryRow("SELECT token,name FROM items WHERE token=? AND "+live, r.PathValue("token"))
	}
	if failed(w, row.Scan(&token, &name)) {
		return
	}
	kind := previews[strings.ToLower(filepath.Ext(name))]
	if preview && kind == "" {
		http.Error(w, "不支持预览", 415)
		return
	}
	f, err := os.Open(filepath.Join(s.dir, token))
	if failed(w, err) {
		return
	}
	defer f.Close()
	if !preview {
		kind = "application/octet-stream"
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	w.Header().Set("Content-Type", kind)
	http.ServeContent(w, r, name, time.Time{}, f)
}

type change struct {
	Name    *string
	Private *bool
	Keep    *bool
}

func readChange(w http.ResponseWriter, r *http.Request) (change, bool) {
	var c change
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&c) != nil || (c.Name != nil && strings.TrimSpace(*c.Name) == "") {
		http.Error(w, "请检查输入，文本请求不能超过 8 MiB", 400)
		return c, false
	}
	return c, true
}

func (s *service) create(w http.ResponseWriter, r *http.Request) {
	var token *string
	var size int64
	q := r.URL.Query()
	isFile := q.Has("filename")
	name := q.Get("filename")
	private, keep := q.Get("private") == "true", q.Get("keep") == "true"
	if !isFile {
		c, ok := readChange(w, r)
		if !ok {
			return
		}
		if c.Name == nil {
			http.Error(w, "缺少文本", 400)
			return
		}
		name = *c.Name
		size = int64(len(name))
		private = c.Private != nil && *c.Private
		keep = c.Keep != nil && *c.Keep
	}
	if private && s.session(r) == 0 {
		http.Error(w, "请先解锁隐私空间", 401)
		return
	}
	if isFile {
		if name == "" || len(name) > 1024 || strings.ContainsAny(name, "/\\\r\n\x00") {
			http.Error(w, "文件名无效", 400)
			return
		}
		s.upload.Lock()
		defer s.upload.Unlock()
		available, err := s.free()
		if failed(w, err) {
			return
		}
		if r.ContentLength > available {
			http.Error(w, "可用空间不足", 507)
			return
		}
		key := rand.Text()
		token = &key
		path := filepath.Join(s.dir, key)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if failed(w, err) {
			return
		}
		size, err = io.Copy(f, io.LimitReader(r.Body, available+1))
		closeErr := f.Close()
		if err != nil || closeErr != nil || size > available {
			os.Remove(path)
			http.Error(w, "上传中断或可用空间不足", 507)
			return
		}
	}
	now := time.Now().Unix()
	expires := now + lifetime
	if keep {
		expires = 0
	}
	_, err := s.db.Exec("INSERT INTO items(name,private,token,size,created,expires) VALUES(?,?,?,?,?,?)", name, private, token, size, now, expires)
	if err != nil && token != nil {
		os.Remove(filepath.Join(s.dir, *token))
	}
	if !failed(w, err) {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *service) update(w http.ResponseWriter, r *http.Request) {
	c, ok := readChange(w, r)
	if !ok {
		return
	}
	unlocked := s.session(r) > 0
	if c.Private != nil && *c.Private && !unlocked {
		http.Error(w, "请先解锁隐私空间", 401)
		return
	}
	var id int64
	err := s.db.QueryRow(`UPDATE items SET private=coalesce(?,private),name=coalesce(?,name),
 size=coalesce(length(cast(? AS blob)),size),
 expires=CASE WHEN ? THEN 0 WHEN ?=0 AND expires=0 THEN unixepoch()+? ELSE expires END
 WHERE id=? AND (private=0 OR ?) AND (token IS NULL OR ? IS NULL) AND `+live+" RETURNING id", c.Private, c.Name, c.Name, c.Keep, c.Keep, lifetime, r.PathValue("id"), unlocked, c.Name).Scan(&id)
	if !failed(w, err) {
		w.WriteHeader(204)
	}
}

func (s *service) remove(w http.ResponseWriter, r *http.Request) {
	var token string
	if failed(w, s.db.QueryRow("DELETE FROM items WHERE id=? AND (private=0 OR ?) AND "+live+" RETURNING coalesce(token,'')", r.PathValue("id"), s.session(r) > 0).Scan(&token)) {
		return
	}
	if token != "" {
		s.unlink(token)
	}
	w.WriteHeader(204)
}

func (s *service) unlink(token string) {
	if err := os.Remove(filepath.Join(s.dir, token)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print(err)
	}
}

func (s *service) clean() {
	s.auth.Lock()
	for key, until := range s.sessions {
		if until <= time.Now().Unix() {
			delete(s.sessions, key)
		}
	}
	s.auth.Unlock()
	rows, err := s.db.Query("DELETE FROM items WHERE expires>0 AND expires<=unixepoch() RETURNING coalesce(token,'')")
	if err != nil {
		log.Print(err)
		return
	}
	defer rows.Close()
	var tokens []string
	for rows.Next() {
		var token string
		if err = rows.Scan(&token); err != nil {
			log.Print(err)
			return
		}
		if token != "" {
			tokens = append(tokens, token)
		}
	}
	if err = rows.Err(); err != nil {
		log.Print(err)
		return
	}
	for _, token := range tokens {
		s.unlink(token)
	}
}
