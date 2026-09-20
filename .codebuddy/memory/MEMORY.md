# MEMORY

## 工作区
- 项目：`d:\code\go\rclone`（rclone 的克隆，Go 1.26，模块名 `github.com/rclone/rclone`）
- 当前版本：v1.76.0（VERSION）
- 环境：Windows / PowerShell。`head`、`sort -o`、`echo` 等 Unix 工具不存在，脚本类测试（`fs/logger` txtar、`fs/config` 的 password-command）在本机会固有失败，不要误判为改动引入。

## 用户偏好
- 用简体中文交流。
- 命名与范围倾向「直白 + 最小」：例如新后端名字直接叫 `139`，只做 `personal_new` 一种存储类型，不做旧版 personal。
- 允许为了正确性付出代价（例如允许未知大小的上传先落临时文件）。
- 提交前不要主动 git commit（用户未要求时绝不提交）。

## rclone 后端开发约定（写代码时直接遵守）
- 后端要提供哈希时，优先看**列表响应里有没有现成摘要**（零成本），而不是下载计算。
  列表里没有摘要才考虑 `Object.Hash` 下载计算，并且必须同时设 `Features.SlowHash`，
  否则 bisync 的快速指纹会触发全量下载。
- 判断"有哈希"要注意算法字段：只接受自己支持的那一种，别把 md5 当成 sha256。
- `Object.Hash` 在服务端没有摘要时返回 `""`（不是 error）：`fs/operations/operations.go:74` 的
  `checkHashes` 遇到空哈希会返回 `hash.None` 并退化成按 size 相等；返回 error 则会被判为"不同"并反复重传。
- 主实现放单文件 `<name>.go`，**不要**拆成 `fs.go`/`object.go`；API 类型放 `api/types.go`。
- 新增后端需要同时改 4 处：`backend/<dir>/`、`backend/all/all.go` 空导入、`docs/data/backends/<name>.yaml`（否则 `fs/registry.go` 会打印 `no overview data found`）、`docs/content/<name>.md`。
- `RegInfo.Name` 可以与目录名不同（先例 `backend/googlephotos`：`Name: "google photos"`, `Prefix: "gphotos"`）；但**包名必须是合法 Go 标识符**，所以目录可以叫 `139`、包名得叫别的。
- 后端写文件的持久化：`m.Set(key, value)` → `fs.ConfigFileSet` → `config.SetValueAndSave` 已经会写盘，不必再调 `config.SaveConfig()`。
- 拷贝/移动的服务端优化走 `Features().Copy` / `Move` / `DirMove`；`fs/operations/operations.go:468-471` 在调用服务端 Move **之前**会先删掉已存在的目标，所以 `Move` 里的重名冲突压力比 `Copy`/`Put` 小。
- 无法设置 mtime 的后端应让 `Precision()` 返回 `fs.ModTimeNotSupported`，`Object.SetModTime` 返回 `fs.ErrorCantSetModTime`，这样 rclone 会退化成只比 size。
- `rest.Call` 把非 2xx 一律当错误；需要自己看状态码时要加 `IgnoreStatus: true`。
- lint 配置见 `.golangci.yml`：revive 的 `var-naming` 会报 `don't use an underscore in package name`，所以别用 `_139` 这种包名。

## 构建标签与 mount 命令（重要，容易误判为「编译漏了」）
- Windows/macOS 上 `rclone mount` 藏在 `cmount` 构建标签后面，本地 `go build` 不带标签就没有该命令。
  关键约束：`cmd/cmount/mount.go:1` = `//go:build cmount && ((linux && cgo) || (darwin && cgo) || (freebsd && cgo) || (openbsd && cgo) || windows)`；
  否则走 `cmd/cmount/mount_unsupported.go`（空包，只为避免 "no buildable Go source files"）。
- 同标签下不同 OS 命令名不同：`cmd/cmount/mount.go:24-36` 里 `cmountOnly := runtime.GOOS != "linux"`，
  非 Linux 时命令名注册为 **`mount`**（别名为 `cmount`），Linux 上才叫 `cmount`。这解释了为什么官方 Windows zip 里有 `rclone mount`。
- `cmd/mount` 只在 Linux 上有实现（`//go:build linux`，bazil.org/fuse，纯 Go，无需标签）；`cmd/mount2` 为 `linux || (darwin && amd64)`；`cmd/nfsmount` 为 `unix`。
- Windows 上带 `-tags cmount` 编译**不需要 WinFsp SDK、不需要 cgo**（cgofuse 在 Windows 走动态加载 winfsp-x64.dll），但**运行时必须装 WinFsp**。
- 官方发布通过 `.github/workflows/build.yml` 的 `gotags: cmount` → `GOTAGS=cmount` → Makefile 的 `BUILDTAGS=-tags "$(GOTAGS)"` 传入。
- 本地复现官方构建：`go build -tags cmount` 或 `make GOTAGS=cmount`（见 docs/content/install.md:475）。
- 判断任意二进制是否带该标签：`rclone version` 会打印 `- go/tags: cmount` 或 `- go/tags: none`。
