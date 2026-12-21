# modsync — 《小丑牌》Mod 的 WebDAV 同步工具

`balatro-modsync` 是一个面向 Windows 与 Linux 的轻量命令行程序：把一个《小丑牌》（Balatro）的 `Mods` 目录通过 WebDAV 安全地同步到另一台机器。程序使用 Go 标准库编写，发布版是无需安装运行时的单个可执行文件。

> 它只处理模组文件，不读取、上传或覆盖 `settings.jkr`、`save.jkr`、`profile.jkr`、`meta.jkr` 等存档/设置。首次使用建议先用 `status` 和 `sync --dry-run` 预演。WebDAV 一次请求只能传一个文件，因此提供原生**压缩后上传模式**；对请求次数受限的坚果云建议直接使用该模式。

## 功能

- **原生压缩后上传（`archive_mode`）**：`sync`/`push` 自动把整个 Mods 树打成确定性的单个 ZIP，同时生成 `.sha256`，一次同步只上传这两个文件，不再为 2272 个小文件发几千次请求。ZIP 仅由文件名、路径和内容决定，时间戳固定，因此模组未改时重复执行是零操作。每个 ZIP 内含 `Mods/...`、`installed-manifest.json`、`README-恢复说明.txt`，CRC、数量和总字节自动复核。`pack` 可在不联网、不需要密码的情况下单独生成同样的压缩包。
- **双向三向合并**：本地状态基线 + 当前本地哈希 + 当前远端内容；新增与更新会自动传播，不靠“最新修改时间覆盖一切”。
- **删除安全**：默认不传播删除。一边删了文件而另一边未改时，会把文件恢复回来；只有显式 `--delete`（或配置 `propagate_deletes: true`）才传播删除，并把旧版本归档到本机历史目录。
- **冲突不静默覆盖**：默认 `skip`，同名文件两边都改过时保留两边原样、列出冲突并返回退出码 1。也可显式选择 `local`、`remote` 或 `newer`；覆盖前自动把被替换的版本保存在历史目录。
- **单向模式**：`push` 只从本地上传到远端；`pull` 只从远端下载到本地。显式单向覆盖同样先备份被替换的一方。
- **WebDAV 兼容性**：Basic 认证、TLS、`PROPFIND Depth:1` 递归（不依赖很多服务器禁用的 `Depth:infinity`）、自动创建远端集合目录、条件 `PUT` / `DELETE`（`If-Match` / `If-None-Match`）、对 429/5xx/暂时网络错误重试。
- **跨平台**：同一份源码交叉编译 Windows / Linux 的 amd64 与 arm64；路径统一用 `/` 表示远端路径，本地再转换。
- **Windows 与 Linux 自动检测 Mods 目录**：Windows 为 `%APPDATA%\Balatro\Mods`；Linux 检查原生 Lovely 的 `~/.local/share/love/Mods` 以及常见 Steam/Proton 前缀，也可手动指定。
- **自动忽略运行时垃圾**：只忽略 `Mods` 顶层由 Lovely 生成的 `lovely` 日志/转储目录；模组自己的 `MyMod/lovely/*.toml` 补丁目录仍会同步。另忽略 `.git`、`__pycache__`、`.DS_Store`、`Thumbs.db`、`desktop.ini`、`*.tmp`、`*.part`、`*.swp`、`*~`。可用配置 `exclude` 增加通配符。
- **凭据不落盘**：配置文件和状态文件没有密码字段；密码只从环境变量或 `--password-stdin` 读入内存。状态文件与历史备份以用户私有权限保存（非 Windows 上为 0600/0700）。

## 获取程序

GitHub Release `v1.1.0` 提供以下预构建产物（源码仓库本身不提交二进制文件）：

| 系统 | 文件 | 说明 |
|---|---|---|
| Windows x64 | `modsync-windows-amd64.exe` | 大多数 Windows 10/11 电脑 |
| Windows ARM64 | `modsync-windows-arm64.exe` | Windows on ARM |
| Linux x64 | `modsync-linux-amd64` | 常见 x86_64 服务器、桌面、Steam Deck |
| Linux ARM64 | `modsync-linux-arm64` | ARM 服务器/设备 |

下载页：[Releases · yakira-neko/balatro-modsync](https://github.com/yakira-neko/balatro-modsync/releases)。发布附件是按平台打包的 `.zip`/`.tar.gz`（内含对应可执行文件、README、配置示例、许可证）以及源码归档；同页的 `SHA256SUMS.txt` 列出这些附件的 SHA-256。Windows 用户下载 `modsync-v1.1.0-windows-amd64.zip` 并解压即可；Linux 用户下载对应 tar.gz，解压后已经是可执行文件。

Linux 首次使用：

```bash
chmod +x modsync-linux-amd64
./modsync-linux-amd64 version
```

Windows PowerShell：

```powershell
.\modsync-windows-amd64.exe version
```

## 压缩后上传（推荐用于坚果云）

坚果云官方限制 WebDAV 访问频率（常见说明为免费版每 30 分钟 600 次、付费版 1500 次请求），首次把包含数千个文件的 Mods 目录逐文件上传很容易收到 `HTTP 503 BlockedTemporarily — Too many requests`。本项目已实测遇到该限流，所以改用压缩包模式：本地只发少量请求，把全部模组作为一个 ZIP 上传。

```powershell
# 1. 只初始化一次。密码仍不保存；--archive 打开压缩后上传。
.\modsync-windows-amd64.exe init `
  --url https://dav.jianguoyun.com/dav `
  --username 你的坚果云邮箱 `
  --remote-dir BalatroModsArchive `
  --archive `
  --archive-name balatro-mods.zip

# 2. 密码仅放进程环境变量。
$env:MODSYNC_PASSWORD = "你的坚果云 WebDAV 应用密码"

# 3. 可选：只在本机打包，不连网、无需密码。
.\modsync-windows-amd64.exe pack --config "$env:APPDATA\balatro-modsync\config.json" --output .\balatro-mods.zip

# 4. 预演、上传、再次同步验证零变更。
.\modsync-windows-amd64.exe status --verbose
.\modsync-windows-amd64.exe sync --dry-run
.\modsync-windows-amd64.exe sync
.\modsync-windows-amd64.exe sync
```

`archive_mode: true` 时实际行为：

1. 扫描真实 Mods 目录并沿用同一套排除规则，忽略顶层 `lovely` 运行时日志等。
2. 在状态目录的 `archive-stage` 子目录中以临时文件方式生成 `<archive_name>` 和 `<archive_name>.sha256`；内容不变时两次生成的 ZIP 字节完全相同。
3. 使用单向 `push` 只上传这两个文件；远端已有且内容未变时零请求写入。远端其他文件默认不删除，专用目录下再次同步通常是“上传 0”。
4. 只要任一 Lua/图片等内容变化，整包哈希会变化，下一次 `sync` 会重新上传完整 ZIP（旧远端版本按单向模式先备份到本机 history）。这是为了规避小文件请求限流而做的取舍。

若已经建过普通配置，无需重来：编辑配置文件加 `"archive_mode": true, "archive_name": "balatro-mods.zip"`，或重新运行 `init --force --archive ...`。压缩模式下不支持 `pull`（它不会把远端 ZIP 自动解压到 Mods）；在另一台机器下载 ZIP 后按包内说明解压即可。`status` 在压缩模式下会在本地 `archive-stage` 生成确定性的打包缓存以计算计划，但不会改 Mods、远端或同步状态。

## 快速开始

下面以 Windows PowerShell 为例；Linux 把密码输入改成 `read -rsp 'WebDAV 密码: ' MODSYNC_PASSWORD; echo; export MODSYNC_PASSWORD`，并把可执行文件名换掉即可。

### 1. 准备 WebDAV 地址与应用密码

`--url` 填 WebDAV 的**基础 DAV 地址**，`--remote-dir` 填其下的一个文件夹名；程序会自动拼接并创建该目录。

常见服务示例（域名、用户名均为占位符，请用自己的实际值）：

- Nextcloud / ownCloud：`--url https://cloud.example.com/remote.php/dav/files/你的用户名 --remote-dir BalatroMods`
- 坚果云：`--url https://dav.jianguoyun.com/dav --remote-dir BalatroMods`，用户名通常为注册邮箱，密码应使用服务提供的 WebDAV/应用密码。
- 通用 WebDAV：`--url https://dav.example.com/dav --remote-dir BalatroMods`

优先使用 HTTPS。若自建服务器只有局域网 HTTP，程序会默认拒绝向非本机地址明文发密码；确认网络可信后可显式加 `--allow-insecure-http` 或在配置里设 `allow_insecure_http: true`。

### 2. 初始化配置

```powershell
.\modsync-windows-amd64.exe init `
  --url https://cloud.example.com/remote.php/dav/files/你的用户名 `
  --username 你的用户名 `
  --remote-dir BalatroMods
```

不指定 `--local-dir` 时自动检测。Windows 上游戏目录通常是：

```text
%APPDATA%\Balatro\Mods
```

Linux 上按顺序检查原生 Lovely 与 Steam/Proton 的常见 Mods 目录；如果自动检测不符合你的发行方式，用 `--local-dir /path/to/Mods` 或环境变量 `BALATRO_MODS_DIR` 指定。`init` 默认写入：

- Windows：`%APPDATA%\balatro-modsync\config.json`
- Linux：`$XDG_CONFIG_HOME/balatro-modsync/config.json` 或 `~/.config/balatro-modsync/config.json`

可用 `--config` 指定别的位置。已有配置默认不覆盖；确认要重写请加 `--force`。密码不会写入配置文件。

### 3. 提供密码

PowerShell：

```powershell
$env:MODSYNC_PASSWORD = "你的 WebDAV 应用密码"
.\modsync-windows-amd64.exe test
```

Linux（不回显输入）：

```bash
read -rsp "WebDAV 密码: " MODSYNC_PASSWORD; echo
export MODSYNC_PASSWORD
./modsync-linux-amd64 test
```

或在 Linux / CI 中经标准输入传入（配置文件里的 `password_env` 指定变量名，默认 `MODSYNC_PASSWORD`）：

```bash
printf '%s\n' "$DAV_SECRET" | ./modsync-linux-amd64 test --password-stdin
```

`--password-stdin` 优先于环境变量。不要把真实密码写进脚本、命令历史或仓库。

### 4. 先看计划，再同步

```powershell
.\modsync-windows-amd64.exe status --verbose
.\modsync-windows-amd64.exe sync --dry-run
.\modsync-windows-amd64.exe sync
```

- `status` 是只读预演，不修改本地、远端或同步状态。
- `sync --dry-run` 展示真正执行 `sync` 时会做哪些操作，同样不写入。
- 首次把已有本地模组集合同步到空远端时，计划应为全部 `上传`，不会删除本地文件。
- 远端目录不存在时，实际同步会自动创建；`test` 会提示“目录尚不存在”，这是正常情况。

换到第二台电脑时，建议先选一个空 Mods 目录或用 `pull` 拉取；若远端、本地都已有内容且同名文件内容不同，默认会报告冲突而不会乱覆盖。

## 命令参考

| 命令 | 作用 |
|---|---|
| `init [选项]` | 生成不存密码的配置 |
| `test` | 只读检测连通性、认证和远端目录 |
| `status [--verbose] [--json]` | 计划预览；普通模式只读，压缩模式生成本地确定性打包缓存但不写远端/Mods/状态 |
| `sync [--dry-run] [--delete] [--conflict 策略]` | 双向同步；`archive_mode` 下为压缩后上传 |
| `push [--dry-run] [--delete]` | 本地 → 远端单向同步；`archive_mode` 下为压缩后上传 |
| `pull [--dry-run] [--delete]` | 远端 → 本地单向同步 |
| `pack [--output ZIP] [--json]` | 仅在本机生成确定性压缩模组包与 `.sha256`，不连网、不需密码 |
| `version` / `help` | 版本/帮助 |

每个命令都支持 `--config 文件`；涉及密码的命令支持 `--password-stdin`；`sync`/`status`/`push`/`pull` 支持 `--json`、`--verbose`、`--dry-run`、`--delete`、`--conflict`、`--concurrency N`、`--state-dir 目录`。`sync` 另有 `--mode two-way|push|pull`，与直接使用 `push`/`pull` 等价。运行 `modsync <命令> --help` 可看该命令的全部参数。

退出码：`0` 成功或无差异；`1` 有未解决冲突或部分文件操作失败；`2` 用法/配置错误（含密码未提供）；`3` 连接、认证或远端目录读取失败。

## 同步语义与冲突处理

### 双向 `sync`

每次成功操作后，程序在本地记录“上次两边一致的 SHA-256 基线”和远端 ETag。下次比较：

- 只有一边新增：上传或下载。
- 只有一边相对基线改动：把改动传到另一边。
- 一边删除、另一边未改：默认恢复缺失文件；启用删除传播后，删除会传到另一边，旧版本进入本地历史目录。
- 两边删除同一文件：直接收敛，不产生操作。
- 一边删除、另一边修改：视为冲突，`newer` 也不猜测；需选择 `local`（保留修改并重新上传）或 `remote`（接受删除并移除另一边），或手动处理。
- 两边都修改成不同内容：冲突。
- 两边独立改成了完全相同的内容：直接收敛为基线，不重复传输。

`--conflict` 可选：

- `skip`（默认）：两边原样保留，不覆盖，列出冲突并返回 1；解决后重跑。
- `local`：本地版本胜出；覆盖远端前把远端版本备份到历史目录。若本地已删除，则删除远端副本（先备份）。
- `remote`：远端版本胜出；覆盖本地前备份本地版本。若远端已删除，则本地删除（先备份）。
- `newer`：两边都有文件时，比较本地 mtime 与 WebDAV `getlastmodified`（精确到秒）；新的胜出并备份旧版本。时钟偏差可能影响判断；删除对修改的冲突仍要求显式方向。

远端文件的哈希检测：PROPFIND 返回的 ETag 与上次基线一致且大小一致时复用基线，不重复下载；远端 ETag 缺失或变化时下载到内存校验 SHA-256。上传/覆盖带条件头，若远端在此期间被别处改掉，服务器返回 412，操作记为失败并保留原基线，下次重新评估，不会把并发版本当成功覆盖。

### 单向 `push` / `pull`

- `push`：本地有的文件新增或覆盖到远端；本地没有的远端文件默认保留，`--delete` 才删除（先备份）。被覆盖/删除的远端旧版本保存在本机历史目录。
- `pull`：远端有的文件新增或覆盖到本地；本地多出的文件默认保留，`--delete` 才删除（先备份）。被覆盖/删除的本地旧版本保存在本机历史目录。

单向模式的“备份远端”意味着覆盖前会把远端旧内容下载到本机历史目录，因此比无备份覆盖多一次下载。

### 压缩后上传（`archive_mode` / `push`）

- 每次实际 `sync`/`push` 都先调用确定性的打包器：ZIP 内文件按路径排序，所有条目使用固定时间戳；仅路径与内容决定 ZIP 字节，因此不修改任何模组时重复 `sync` 不会重复上传。
- 打包先写同目录临时文件，`fsync` 后原子替换，再重新打开逐条目读取以校验 CRC、文件数、总字节；`.sha256` 格式为 `<64位小写hex>  <archive_name>\n`。
- 上传阶段只看暂存目录里的归档与 sidecar（两个文件），不会把 2272 个小文件逐个 PUT。远端已有同名归档且哈希不同就覆盖并先备份旧包；哈希相同则零操作。`pull` 在该模式返回用法错误。
- 打包结构是可恢复 ZIP：`Mods/<各模组相对路径>`、`installed-manifest.json`（各顶层模组文件数、字节数、树 SHA-256 与总内容 ID）、`README-恢复说明.txt`。不包含顶层 `Mods/lovely`、存档、密码或 Lovely 注入器。
- 压缩包是无加密的普通 ZIP，只用于减少 WebDAV 请求次数；若任一文件变化，整包哈希变化、整包重新上传，这是与逐文件增量同步的取舍。

### 历史备份位置

状态目录默认是用户配置目录下的 `state`：

- Windows：`%APPDATA%\balatro-modsync\state`
- Linux：`~/.config/balatro-modsync/state`（遵循 `XDG_CONFIG_HOME`）

状态文件是 `state-<id>.json`，`id` 由本地目录绝对路径和完整远端 URL 派生；更换本地目录或远端地址会自动启用新基线，避免把旧基线误当成大量删除。历史备份在 `history/<id>/<yyyymmdd-hhmmss>/` 下，例如 `remote-before-overwrite/`、`local-before-overwrite/`、`remote-deleted/`、`local-deleted/`。恢复时退出游戏，把备份文件复制回对应 Mods 路径即可。程序不会自动清空历史目录。

## 配置文件

`init` 写出的 JSON 字段：

| 字段 | 默认 | 含义 |
|---|---|---|
| `url` | 必填 | WebDAV 基础 URL；不要在 URL 中嵌入账号密码 |
| `username` | 必填 | Basic 认证用户名 |
| `remote_dir` | `BalatroMods` | 远端基础 URL 下的相对目录；设为空字符串可把 URL 本身作为模组根目录 |
| `local_dir` | 自动检测 | Balatro 的 Mods 目录 |
| `password_env` | `MODSYNC_PASSWORD` | 从哪个环境变量读密码 |
| `concurrency` | `4` | 并行上传/下载数，1–16 |
| `timeout_seconds` | `30` | 单次 HTTP 请求超时秒数，3–600 |
| `retries` | `2` | 网络错误/408/429/5xx 重试次数，0–10 |
| `conflict_policy` | `skip` | 双向冲突策略 `skip`/`local`/`remote`/`newer` |
| `propagate_deletes` | `false` | 双向同步是否传播删除；`--delete`/`--delete=false` 可按次覆盖 |
| `archive_mode` | `false` | `true` 时 `sync`/`push` 自动压缩为单个 ZIP + `.sha256` 后上传 |
| `archive_name` | `balatro-mods.zip` | 压缩模式归档文件名；必须是不含目录的 `.zip` 文件名 |
| `allow_insecure_http` | `false` | 是否允许非本机 HTTP；只应在可信内网使用 |
| `exclude` | `[]` | 额外忽略规则；支持相对路径通配符如 `*.bak`、`docs/` |

示例见 [config.example.json](config.example.json)。JSON 不允许未知字段，写错字段会直接报错而不是静默忽略。

## 安全与限制

- WebDAV Basic 认证在 HTTPS 下才受传输加密保护；程序默认拒绝非本机明文 HTTP。密码不落盘，但环境变量对本机同用户进程可见，敏感环境请用应用专用密码与合适的终端权限。
- 目前只实现 Basic 认证（Nextcloud/ownCloud、坚果云等常用 WebDAV 均支持）；仅接受 Digest 认证的服务器不能直接使用。TLS 使用操作系统根证书校验，自签证书请先加入系统信任库，程序不提供“跳过证书验证”开关。
- 远端保存的是原始模组文件或未加密 ZIP，不提供加密。不要往 Mods 目录放私密文件；共享 WebDAV 目录的权限由你的服务控制。
- 符号链接不被跟随，会在 `提示` 中列出并跳过。空目录不单独建基线（有文件才会形成目录，本地删除后空目录会尝试清理）。
- 远端只在首次/变更校验时把文件读入内存；首次拉取大模组包时内存占用约为变更文件总大小，并发传输也同时占用相应缓冲。
- Windows 无法安全表示远端仅大小写不同或 Windows 保留名的路径时，相关下载会报错而不是写到别处；Linux 上创建的带 `: * ?` 等字符的文件在同步到 Windows 时会失败并列出。请尽量用跨平台安全文件名。
- 这是文件级同步，不解析 Steamodded 模组依赖，也不验证某个模组与游戏版本兼容。删掉 `smods` 或 Lovely 运行时会影响全部模组，请先用 `status --verbose`。
- `pull` 到一台本来有本地模组的机器时，单向语义就是远端优先；不同内容会备份后覆盖。想合并两个已有库请用双向 `sync` 先看冲突。
- **WebDAV 请求预算**：逐文件同步一次需要约“文件数 + 目录数 + 列表”的请求，含几千文件的大型整合包可能超过服务商的请求频率配额（例如坚果云会返回 `503 BlockedTemporarily`）。这类服务请选 `archive_mode`，通常一次同步只产生个位数到十几次请求。被限流后应停止请求，等待服务恢复，不要用提高并发来重试。
- 本工具已在 Windows 上运行自动化测试并交叉编译 Linux 版本；Linux 二进制使用 Go 标准库、无 CGO/外部动态库依赖，但本机测试环境是 Windows，未在真实 Linux 桌面/服务器上执行 Linux 二进制。测试使用实现了相同 HTTP/WebDAV 方法的进程内服务器，覆盖认证、递归 PROPFIND、MKCOL、条件 PUT/DELETE、增量、删除、冲突、备份、单向模式、路径安全、确定性压缩打包、`.sha256`、压缩模式上传与未变零操作；另针对真实第三方 WebDAV 的认证、限流和压缩模式上传结果以当次运行记录为准。

## 从源码构建与测试

需要 Go 1.23 或更新版本，无第三方依赖：

```bash
cd balatro-modsync
go test ./...
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=1.1.0" -o dist/modsync-windows-amd64.exe .
GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=1.1.0" -o dist/modsync-linux-amd64 .
GOOS=windows GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=1.1.0" -o dist/modsync-windows-arm64.exe .
GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=1.1.0" -o dist/modsync-linux-arm64 .
```

Windows 下如果 Go 缓存目录受权限限制，可把 `GOCACHE`、`GOPATH` 指到可写目录，并设 `GOTOOLCHAIN=local` 使用本机 Go。

## 目录结构

```text
balatro-modsync/
  main.go                   CLI 入口与中文报告
  internal/config/          配置、路径检测、密码来源
  internal/dav/             WebDAV 客户端
  internal/bundle/          确定性 ZIP 打包、清单、CRC 自检、SHA-256 sidecar
  internal/syncer/          扫描、基线、三向同步、冲突/历史
  internal/davtest/         进程内 WebDAV 测试服务器（不进入可执行文件）
  main_test.go              CLI 集成测试
  internal/syncer/engine_test.go
  internal/bundle/bundle_test.go
  config.example.json
```
