# TuneDav

[GitHub Releases](https://github.com/Zlion-Y/TuneDav/releases)

TuneDav 是单文件 Go 音乐服务。在线搜索和歌单导入支持网易云与酷狗，网页与 WebDAV 共用洛雪音源解析。TuneDav 也能直接通过 SMB、FTP 和 SFTP 提供只读曲库。

发现页提供网易云和酷狗的排行榜与推荐歌单。可按平台筛选、预览前 30 首曲目，再将完整歌单导入曲库。

## 版权与免责声明

- TuneDav 是自托管的曲库管理和播放软件。项目不提供、托管或分发侵犯版权的资源。公开仓库和发行包不附带音乐录音、歌词、专辑封面、第三方音源脚本或平台账号凭据。
- 请仅导入、播放和共享你有权使用的内容，遵守适用法律及来源平台的服务条款。未经授权，请勿使用本项目下载、转播、公开分享他人作品或绕过平台的访问限制。作品和相关商标的权利归各自权利人所有。
- 软件按现状提供。部署者应负责其导入的资源、访问权限和分享范围。涉及本仓库或发行文件的版权问题，可通过 [GitHub 版权举报流程](https://docs.github.com/en/site-policy/content-removal-policies/guide-to-submitting-a-dmca-takedown-notice)提交。

## 构建与启动

需要 Go 1.26 或更新版本，前端随 Go 二进制嵌入，无需安装前端依赖。

```bash
go build -o tunedav .
./tunedav -port 18765 -data ./data
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o tunedav-linux-arm64 .
```

首次启动创建 `admin`。可通过 `ADMIN_PASSWORD` 设置初始密码，否则启动日志会打印随机密码。指定 `-bind 127.0.0.1` 可以配合本机反向代理。WebDAV 地址为 `http://设备地址:18765/dav/`，账号密码与网页相同。支持 Basic 和 Digest。在反向代理上使用 HTTPS 时应转发 WebDAV 方法和 Range 请求头。

## SMB、FTP 和 SFTP

三个协议按端口独立启用，默认关闭。以下示例绑定服务器的局域网 IP，开放只读共享，不需要 Samba、FTP 守护进程或系统 SFTP。请把地址替换为服务器实际 IP，并预先在服务环境中配置 `TUNEDAV_SHARE_PASSWORD`。

```bash
./tunedav -data ./data -share-bind 192.168.1.244 -share-user music \
  -smb-port 445 -ftp-port 2121 -sftp-port 2022
```

- SMB2/3 的共享名为 `TuneDav`，例如 `smb://192.168.1.244/TuneDav`。Windows 客户端可用 `\\192.168.1.244\TuneDav`。
- FTP 用被动模式，默认控制端口由 `-ftp-port` 指定，数据端口为 `30000–30019`。可用 `-ftp-passive-first` 和 `-ftp-passive-last` 调整。普通 FTP 明文传输，仅在可信局域网使用。传入 `-ftp-cert` 和 `-ftp-key` 可启用必须加密的显式 FTPS。
- SFTP 示例地址为 `sftp://192.168.1.244:2022`。首次启用时生成独立主机密钥，位于数据目录的 `share-sftp-host-key.pem`，备份时一并保留。

共享包含在线歌单、本地音乐和收藏，沿用现有音质偏好、音频标签和 `.jpg`、`.lrc`。音源文件首次打开时解析并获得实际大小。共享账号独立于网页账号，不能写入或删除曲库内容。

## 版本与更新

`tunedav -version` 显示程序版本。Linux 发布版可以在「设置 → 程序更新」检查 GitHub Releases，或上传对应架构的 `.update.zip`。两种方式均验证 TuneDav 的 Ed25519 签名、程序摘要、目标架构和递增版本。安装替换程序并重启，上一版程序保留为同目录的 `.previous` 文件。

从源码使用自己的发布签名时，可以这样构建更新包。私钥存放在源码目录之外，公钥放入服务数据目录的 `update.pub`，也可以用 `-update-key` 指定。`-update-repo` 可指定发布仓库。

```bash
go run ./cmd/tunedav-release -generate-key -key /secure/tunedav-release.private
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w -X main.version=v0.1.1' -o tunedav-linux-arm64 .
go run ./cmd/tunedav-release -version v0.1.1 -arch arm64 -key /secure/tunedav-release.private -binary ./tunedav-linux-arm64
```

把 `tunedav-linux-arm64.update.zip` 附到 GitHub 的 `v0.1.1` 稳定版 Release。自更新需要程序目录可写，Windows 构建可运行服务并显示版本。

### 从旧版本更新

停止旧实例并备份整个数据目录，再用新二进制和原有 `-data` 启动。更新会继续使用旧 SQLite 库和封面缓存。旧平台歌单可在管理界面查看及删除，从在线搜索、导入、解析和 WebDAV 列表中移除。已有网易云和酷狗曲目会继续使用已有平台 ID，歌单刷新按平台 ID 复用曲目记录，并保留收藏。

网页的同源代理设置沿用数据库的 `proxy` 值，新建库默认开启。新版 WebDAV 独立使用同源代理，旧版 `proxy=0` 对 WebDAV 无影响。仅当客户端可访问音频 CDN 且能够正确处理跳转时，才需要打开「WebDAV 直链重定向」。

## 在线解析与 Halcyon

1. 在「我的歌单」输入网易云或酷狗的歌单页链接，也可选择平台后填写数字 ID。酷狗数字使用 `specialid`。无法识别的短分享链接可以在浏览器展开后复制歌单页链接。
2. 在「音源管理」导入并启用自己有权使用的洛雪音源。首次启动也可从 `-sources-dir` 指定的本地目录导入脚本，默认 `./sources`。测速使用库内对应平台的曲目，需要先导入歌单。
3. 网页和 WebDAV 根据音质设置解析，可按音质逐级回退。链接经过短 Range 请求确认音频类型，有效期内复用。同一曲目和音质的并行解析合并执行。代理拿到失效响应时会尝试备用音源。
4. WebDAV 文件名以歌名生成，重名时才加后缀，旧版带曲目 ID 的地址可继续访问。目录列出已知的音频长度，未解析时留空。`HEAD` 和 Range 读取使用同一份音频大小。通过 TuneDav 代理的在线 MP3 和原生 FLAC 使用各自的标准音频标签提供歌名、歌手、专辑以及可取得的封面和歌词，原始音频帧无需转码。内嵌封面最长边可达 768 像素，小尺寸原图保持原始分辨率。其他格式沿用上游音频。目录还提供同名 `.jpg`、`.lrc` 和歌单 `cover.jpg`。Halcyon 更新目录索引后，播放曲目时可触发标签读取，曲库列表的时长仍取决于客户端是否保存播放时读取的数据。

服务可识别音源返回的错误页和不可读链接。两平台搜索与歌单导入成功仅代表元数据可用。歌曲播放仍依赖所配置的洛雪音源、可用音质和上游许可。使用高音质时，目录文件名沿用配置的扩展名，实际音频类型以 `HEAD` 和 `GET` 的 `Content-Type` 为准。

## 改动范围与验收项

| 模块 | 改动范围 | 核心验收 |
| --- | --- | --- |
| `platforms.go` | 网易云与酷狗的搜索、歌单输入、分页和字段映射 | 两平台搜索、导入和刷新，网易云批量补齐保持排序，酷狗封装 JSON 和版本哈希，单个平台异常时仍可看另一平台 |
| `library.go`、`api.go`、`db.go` | 歌名、歌手和时长匹配，封面及歌词缓存，事务更新歌单 | 同名错误版本被排除，旧曲目 ID 和收藏保留，本地文件及歌词正常 |
| `sources.go`、`lx.go`、`media.go` | 洛雪脚本调用、超时、音质降级、链接检测、并发合并、短缓存和失效回退 | HTML 和错误响应被排除，链路过期后换源，浏览器及 WebDAV 共用缓存 |
| `webdav.go` | 在线文件定位、PROPFIND 属性、真实 HEAD、同源 Range 代理 | Basic/Digest、目录 207、HEAD 长度与类型、完整 GET、Range 206、无效 Range 416、收藏与 sidecar |
| `web/` | SPlayer 式导航、常驻播放器、队列抽屉和全屏歌词，沿用管理页面 | 桌面和手机布局、播放暂停、进度、队列、歌词同步、音量、后台设置 |
| `main.go`、`go.mod` | 嵌入 Web、启动与 Go 构建版本 | 本机构建、ARM64 构建、独立数据目录启动 |

```bash
go test -count=1 -v ./...
go vet ./...
node --check web/app.js
node --check web/update.js
```

测试用本机合成静音字节和模拟平台响应。需要用浏览器或 WebDAV 客户端连接独立样本时，可以运行以下命令。实例使用临时数据，测试账户是 `admin` / `fixture-test-only`。

```bash
TUNEDAV_TEST_BIND=127.0.0.1:18767 go test -run '^TestFixtureServer$' -v -timeout 15m .
```
