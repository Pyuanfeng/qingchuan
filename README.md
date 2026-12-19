# 轻传 Qingchuan

在电脑上粘贴一段文字，拿起手机就能逐句复制。把视频拖进网页，另一台设备打开同一个地址就能播放，也可以把下载链接发给朋友。

轻传是一个自托管的文件与文本传输工具。网页内嵌在单个 Go 程序里，SQLite 保存文本和文件信息，原文件直接写入磁盘。部署时无需单独安装数据库或前端运行环境。

[界面截图](#界面截图) · [Docker 部署](#docker-部署) · [本机运行](#本机运行) · [配置与备份](#配置与备份)

## 界面截图

![轻传桌面首页，包含快速发送、空间切换、搜索、保存期限和下载操作](docs/screenshots/home.png)

| 选择空间和保存期限 | 在笔记里拖选多句 | 预览图片并复制下载地址 |
| :---: | :---: | :---: |
| ![在手机上发送一条长期保存的隐私笔记](docs/screenshots/send.png) | ![笔记中选中两句话，松开即可复制](docs/screenshots/note.png) | ![图片预览窗口提供下载和复制下载地址两个操作](docs/screenshots/preview.png) |

## 日常使用

- **发送**　点击「上传文件」或「写文本」，也可以把文件拖到「快速发送」区域，或按 `Ctrl + V` 粘贴文本和截图。
- **取用**　点击文本打开笔记。点一句就复制一句，拖过多句后松开即可一起复制。手机上长按后拖动，也可以直接点「复制全文」。
- **预览**　点击图片或视频可在页面内查看。视频支持拖动进度，能否播放取决于浏览器支持的编码。
- **查找**　按 `/` 搜索文件名或文本内容，也可以按文件、文本和长期保存筛选。
- **留存**　内容默认保留 72 小时。通过「更多操作」可改为长期保存，取消长期保存后重新计时 72 小时。

**新内容默认发到公开空间。** 任何能打开网页的人都能上传、下载、编辑公开文本和删除公开内容。发送前把「可见范围」改为「隐私空间」，即可用 4 位或 6 位数字 PIN 限制浏览和管理。

**文件直链可以免密下载。** 即使文件在隐私空间，拿到链接的人也能直接下载该文件。移动空间不会更换链接，删除文件或文件到期后链接失效。跨设备分享时，请从接收方也能访问的 IP 或域名打开轻传，再点「复制下载地址」。

## Docker 部署

以下命令适用于安装了 Git 和 Docker 的 Linux 服务器，在 Bash 中执行。镜像直接从仓库源码构建，服务器无需安装 Go。

### 1. 获取源码并构建镜像

```bash
git clone https://github.com/Pyuanfeng/qingchuan.git
cd qingchuan

docker build -t qingchuan:local -f - . <<'EOF'
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /qingchuan .

FROM scratch
COPY --from=build /qingchuan /qingchuan
ENTRYPOINT ["/qingchuan", "-listen", ":8787", "-data", "/data"]
EOF
```

### 2. 设置 PIN 并启动

在同一个目录里执行以下命令。按提示输入 4 位或 6 位数字，输入时终端不会显示 PIN。

```bash
mkdir -p data
read -rsp '设置隐私空间 PIN（4 或 6 位数字）' QINGCHUAN_PIN
echo
docker run -d --name qingchuan \
  --restart unless-stopped \
  -p 80:8787 \
  -v "$PWD/data:/data" \
  -e QINGCHUAN_PIN="$QINGCHUAN_PIN" \
  qingchuan:local
unset QINGCHUAN_PIN
```

### 3. 打开轻传

在浏览器访问 `http://服务器IP/`。云服务器需放行 TCP 80 端口。如果 80 端口已占用，可将映射改为 `-p 8787:8787`，访问 `http://服务器IP:8787/`。

需要通过域名提供 HTTPS 时，可将端口映射改为 `-p 127.0.0.1:8787:8787`，让宿主机的反向代理转发到 `http://127.0.0.1:8787`，并传递 `X-Forwarded-Proto: https`。

```bash
docker logs --tail 30 qingchuan
curl -fsS http://127.0.0.1/api/items
```

使用默认的 80 端口映射时，第二条命令会返回公开空间的 JSON 列表。

## 本机运行

安装 [Go 1.24 或更高版本](https://go.dev/dl/) 和 Git，在终端执行以下命令。已经下载源码时，直接在项目目录执行 `go run .` 即可。

```bash
git clone https://github.com/Pyuanfeng/qingchuan.git
cd qingchuan
go run .
```

打开 [http://127.0.0.1:8787](http://127.0.0.1:8787/) 即可使用公开空间。首次使用隐私空间时，点击「设置 PIN」完成初始化。

要在局域网内使用，先在本机设置好 PIN，再按 `Ctrl + C` 停止服务，在原目录执行 `go run . -listen :8787`。其他设备访问 `http://电脑的局域网IP:8787/` 即可。

需要独立运行时，执行 `go build -o qingchuan .`，然后运行 `./qingchuan`。Windows 下使用 `go build -o qingchuan.exe .` 和 `.\qingchuan.exe`。

## 配置与备份

| 设置 | 默认值 | 用途 |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8787` | HTTP 监听地址。使用 `:8787` 可监听所有网络接口。 |
| `-data` | `./data` | 数据目录，相对路径从程序启动时的工作目录计算。 |
| `QINGCHUAN_PIN` | 未设置 | 环境变量优先于数据库中的 PIN，只对当前进程生效。首次监听非本机地址时，需提供此变量或提前在本机初始化 PIN。 |

**存储与清理**　文件上传会为磁盘预留 5 GiB。文本请求上限为 8 MiB。内容到期后立即不可访问，服务在启动时和运行期间每 10 分钟清理过期数据。

**备份与迁移**　先停止服务，完整复制 `data/`。其中 `qingchuan.db` 保存文本和文件信息，`files/` 保存文件原件。使用环境变量设置的 PIN 需在新环境中重新提供。

**更新 Docker 版本**　在原项目目录执行 `git pull --ff-only`，重新执行第 1 步中的 `docker build` 命令。构建成功后，用下面的命令停止并移除旧容器，再按第 2 步使用同一个数据目录重建容器。

```bash
docker stop qingchuan
docker rm qingchuan
```
