---
name: hot-update-verification
description: 对 bililive-go 执行完整的端到端热更新实战验收（覆盖 Linux 原生程序与 Docker 真实卷挂载双形态）。用于验证从旧正式版（如 v0.8.4）热更新到待发布版本的配置兼容、IO 统计数据库 migration、旧版作为 Launcher 启动新版、跨版本工具下载期启动稳定性，以及活跃直播间强制热更新后的自动续录与中断录像转 MP4 闭环。
---

# bililive-go 热更新全链路实战验收（Linux 原生 + Docker 卷挂载）

本 Skill 沉淀了一套可重复执行的端到端热更新验收策略，用于在发版前或合入多组 PR 后，通过**真实旧版二进制 + 真实旧版 Docker 镜像 + 本地 Mock 版本 API + 真实活跃直播间录制**验证热更新全链路是否可靠。

> **隐私与安全纪律**：
> - 所有测试产物必须放在独立临时目录（如 `mktemp -d` 创建的目录），严禁污染工作区或提交临时配置/录像/数据库。
> - 严禁将任何本机绝对路径、用户名、主机名、私有内网 IP、本地已安装软件清单、真实直播间号或 Cookie/Token 写入受 Git 跟踪的文件或提交信息。
> - 验证结论必须附带实际命令输出与 `ffprobe` / `sqlite3` / API 真实证据，禁止仅凭静态代码阅读宣称通过。

---

## 一、核心验收矩阵（6 大必验项）

每次完整热更新验收需在 **Linux 原生程序** 与 **Docker 真实卷挂载容器** 两种形态下分别核验以下 6 项指标：

| 维度 | 验收标准 | 证据来源 |
| :--- | :--- | :--- |
| **1. 旧版 Launcher 托管与原地切换** | 旧版主程序收到更新后转为 Launcher，数秒内拉起新版且无回滚；Docker 形态下容器不重启（`RestartCount == 0`），且 `docker restart` 冷重启后仍从卷内 `launcher-state.json` 拉起新版 | `/api/info`（`app_version`、`is_launcher_managed`、`launcher_pid`）、`launcher-state.json`、`docker inspect` |
| **2. 旧版 `config.yml` 兼容性** | 基于旧发布版自带的原生 `config.yml` / Docker `config.yml` 直接升级，新版正常加载且保留既有房间、后处理、只读工具目录等配置项，无解析错误 | 启动日志无 config 错误、`/api/lives` 房间列表一致、配置文件字段完整 |
| **3. 数据库与 IO 统计平滑 Migration** | 升级前生成的 `iostats.db`、`lives.db`、`pipeline.db` 在新版平滑迁移（WAL 模式与 `schema_migrations` 正常），历史统计保留，大跨度降采样接口全部返回 `err_no: 0` | `sqlite3` 迁移前后对比、`/api/iostats`、`/api/iostats/disk`、`/api/iostats/memory` 30 天查询响应 |
| **4. 外置工具下载期启动稳定性** | 当新版新增或升级外置工具（如新版 `node`、`biliLive-tools` 等）时，下载解压期间 HTTP API 与 Launcher 握手立即就绪、不触发启动超时回滚、日志无 panic；Docker 下只读工具目录与可写挂载卷协同工作 | 过渡期日志、`external_tools` 目录新旧版本并存、`RestartCount == 0` |
| **5. 活跃录制保护与强制热更新续录** | 活跃录制期间不带 `force_now` 调用 `/api/update/apply` 返回 `409 Conflict`；带 `{"force_now": true}` 后完成切换，新工具就绪后自动恢复录制同一直播间并持续写入新文件 | `409` 响应体、升级后 `/api/lives`（`recording: true`）、新录制文件持续增长 |
| **6. 中断录制挽救与转 MP4 闭环（双跳法）** | 强制热更新中断活跃录制时，被中断的非空 FLV 在关机前可靠写入 `pipeline_tasks`（`pending`），新版启动后自动完成 `fix_flv -> convert_to_mp4` 并产出可解码播放的 `.mp4` | `pipeline_tasks`（`status=completed`）、磁盘 `.mp4` 文件、`ffprobe` 音视频流与时长校验 |

> **为什么需要「双跳检验法」**：
> - **第一跳（旧发布版 -> 目标版 A）**：检验老版本二进制/老镜像作为 Launcher 的真实兼容、旧配置迁移、IO 统计迁移与工具升级稳定性。需注意：若旧发布版自身存在关机未等待录制器收尾的历史缺陷，第一跳中旧进程退出可能无法把旧版中断文件写入 `pipeline.db`，此时应如实记录为旧版既有行为。
> - **第二跳（目标版 A -> 目标版 B）**：立即对正在录制的**目标版 A** 再次触发强制热更新到**目标版 B**，专门检验**当前最新代码**在强制热更新关闭序列（`ListenerManager.Close -> RecorderManager.Close -> PipelineManager.Close`）中是否能 100% 挽救被中断的非空录像并在新版启动后自动转 MP4。

---

## 二、前置准备与产物构建

### 1. 检查基础命令行依赖
按需确认当前环境具备以下通用工具（缺少某项时明确标注受限范围，不可虚报）：
- 构建与版本控制：`git`、`go`、`make`、`yarn`、`tar`、`sha256sum`
- 验收与探针：`curl`、`jq`、`sqlite3`（若需验证 MP4 可使用录制器下载的 `ffprobe`/`ffmpeg`）
- 容器测试：`docker`（且当前用户具备合法访问 Docker Daemon 的权限）
- GitHub 发布包获取：`gh` 或直接从 GitHub Releases 下载

### 2. 创建隔离临时目录并获取旧版基线
```bash
export WORK_DIR="$(mktemp -d -t bgo-hotupdate-XXXXXX)"
export BASE_TAG="v0.8.4"   # 按需替换为目标基准旧版 tag

mkdir -p "$WORK_DIR/old-release" "$WORK_DIR/pkg-a" "$WORK_DIR/pkg-b"

# 获取旧版 Linux release 压缩包（与线上真实用户一致）
gh release download "$BASE_TAG" -R bililive-go/bililive-go \
  -p "bililive-linux-amd64.tar.gz" -D "$WORK_DIR/old-release"
tar -xzf "$WORK_DIR/old-release/bililive-linux-amd64.tar.gz" -C "$WORK_DIR/old-release"
"$WORK_DIR/old-release/bililive-linux-amd64" --version
```

### 3. 编译两份带正式版本号的目标 Release 包（用于双跳）
在待测仓库根目录（或待测集成分支 worktree）执行：
```bash
# 先确保前端已构建（若仅验证最新前端+后端）
make build-web

# 目标版 A（例如 v0.9.101）
make build VERSION=v0.9.101 PLATFORM=linux ARCH=amd64 NO_TELEMETRY=1
cp bin/bililive-linux-amd64 "$WORK_DIR/pkg-a/bililive-linux-amd64"
tar -czf "$WORK_DIR/pkg-a/bililive-linux-amd64.tar.gz" -C "$WORK_DIR/pkg-a" bililive-linux-amd64

# 目标版 B（例如 v0.9.102，与 A 代码一致但版本号递增，供第二跳验证）
make build VERSION=v0.9.102 PLATFORM=linux ARCH=amd64 NO_TELEMETRY=1
cp bin/bililive-linux-amd64 "$WORK_DIR/pkg-b/bililive-linux-amd64"
tar -czf "$WORK_DIR/pkg-b/bililive-linux-amd64.tar.gz" -C "$WORK_DIR/pkg-b" bililive-linux-amd64

# 编译本地 Mock 版本 API 服务器
go build -o "$WORK_DIR/update-mock-server" ./test/update-mock-server
```

> **重要避坑**：
> 1. `update-mock-server` 启动时会向上查找 `go.mod` 定位仓库根目录，因此启动时工作目录（`cwd`）必须位于仓库（或 worktree）目录内。
> 2. 为防止读取到本地未跟踪的 `test/update-mock-server.env` 导致 `prerelease` 等参数偏离预期，启动时务必显式传入 `-prerelease=false -always-update=true`（若需测试预发布则显式传 `-prerelease=true`）。

---

## 三、形态一：Linux 原生程序热更新全链路测试

### 1. 准备独立运行目录与旧版配置
完全基于旧版发布包自带的 `config.yml` 做最小改动，保留旧版原始字段与结构以验证配置兼容性：
- 分配独立空闲端口（如 `127.0.0.1:18080`）与独立 Mock 端口（如 `18888`）
- 将 `out_put_path`、`log.out_put_folder`、`app_data_path`、`tool_root_folder` 全部指向 `$WORK_DIR/native/` 下全新空目录（确保真实经历外置工具从零下载与跨版本升级）
- 开启后处理：`on_record_finished.fix_flv_at_first: true`、`convert_to_mp4: true`、`delete_flv_after_convert: false`（保留原 FLV 与 MP4 方便比对）
- 关闭自动更新后台干扰：`update.auto_check: false`、`update.auto_download: false`
- 在 `live_rooms` 中填入一个当前稳定开播的公开直播间 URL（如 `https://live.douyin.com/<public-room-id>`，`is_listening: true`）

### 2. 启动 Mock Server（提供目标版 A）与旧版原生程序
```bash
# 1) 在仓库目录内启动 Mock Server（绑定 0.0.0.0，显式 -prerelease=false）
"$WORK_DIR/update-mock-server" \
  -host 0.0.0.0 -port 18888 -public-host 127.0.0.1 \
  -prerelease=false -always-update=true \
  -package "$WORK_DIR/pkg-a/bililive-linux-amd64.tar.gz" \
  -version 0.9.101 -changelog "Native E2E hot-update test" \
  > "$WORK_DIR/native/mock-a.log" 2>&1 &
MOCK_PID=$!

# 2) 将旧版二进制复制到原生隔离运行目录，并使用隔离 HOME 与 VERSION_API_URL 启动
mkdir -p "$WORK_DIR/native/home"
cp "$WORK_DIR/old-release/bililive-linux-amd64" "$WORK_DIR/native/bililive-linux-amd64"
chmod +x "$WORK_DIR/native/bililive-linux-amd64"
HOME="$WORK_DIR/native/home" \
VERSION_API_URL="http://127.0.0.1:18888/api/versions" \
"$WORK_DIR/native/bililive-linux-amd64" -c "$WORK_DIR/native/config.yml" \
  > "$WORK_DIR/native/bgo.log" 2>&1 &
OLD_PID=$!
```

### 3. 等待旧版基线就绪并采集升级前证据
待旧版完成初始工具下载并开始真实录制公开直播间（持续录 15~20 秒以上，确认输出目录出现持续增长的非空 `.flv`）：
```bash
# 记录旧版进程与版本信息
curl -s http://127.0.0.1:18080/api/info | jq '{app_version, pid, is_launcher_managed}'
curl -s http://127.0.0.1:18080/api/lives | jq '.[] | {status, listening, recording}'

# 记录升级前 iostats.db 基线
sqlite3 "$WORK_DIR/native/.appdata/db/iostats.db" \
  "PRAGMA journal_mode; SELECT * FROM schema_migrations; SELECT count(*) FROM io_stats; SELECT count(*) FROM memory_stats;"
```

### 4. 第一跳强制热更新（旧版 -> 目标版 A）
```bash
# 1) 检查并下载更新
curl -s http://127.0.0.1:18080/api/update/check | jq '{available, current_version, target: .latest_info.version}'
curl -s -X POST http://127.0.0.1:18080/api/update/download | jq .
# 轮询 /api/update/status 直到 .state == "ready"

# 2) 验收活跃录制保护：不带 force_now 必须返回 HTTP 409
curl -s -w "\nHTTP=%{http_code}\n" -X POST -H 'Content-Type: application/json' \
  -d '{}' http://127.0.0.1:18080/api/update/apply

# 3) 触发强制热更新
curl -s -w "\nHTTP=%{http_code}\n" -X POST -H 'Content-Type: application/json' \
  -d '{"force_now": true}' http://127.0.0.1:18080/api/update/apply
```

### 5. 核验第一跳切换、工具下载稳定性、IO 迁移与续录
等待新版本拉起并完成跨版本外置工具（如新版 `node`、`biliLive-tools`）下载：
1. **Launcher 稳定性**：确认 `/api/info` 返回 `app_version: "v0.9.101"`、`is_launcher_managed: true`、`launcher_pid == $OLD_PID`，日志无回滚/panic；检查 `.appdata/launcher-state.json`。
2. **新工具下载**：检查 `tools/linux/amd64/node/`、`tools/linux/amd64/biliLive-tools/` 已自动落盘新版工具，且下载期间 `/api/info` 持续可用。
3. **IO 统计 Migration 与大跨度查询**：
   ```bash
   NOW_MS=$(($(date +%s) * 1000))
   OLD_MS=$((NOW_MS - 30 * 86400 * 1000))
   sqlite3 "$WORK_DIR/native/.appdata/db/iostats.db" \
     "PRAGMA journal_mode; SELECT * FROM schema_migrations; SELECT count(*) FROM io_stats; SELECT count(*) FROM memory_stats;"
   curl -s "http://127.0.0.1:18080/api/iostats?start_time=${OLD_MS}&end_time=${NOW_MS}&aggregation=hour" | jq '{err_no, count: (.data.stats | length), first_ts: .data.stats[0].timestamp}'
   curl -s "http://127.0.0.1:18080/api/iostats/disk?start_time=${OLD_MS}&end_time=${NOW_MS}" | jq '{err_no, count: (.data.stats | length)}'
   curl -s "http://127.0.0.1:18080/api/iostats/memory?start_time=${OLD_MS}&end_time=${NOW_MS}&aggregation=hour" | jq '{err_no, stats_count: (.data.stats | length), first_ts: .data.stats[0].timestamp}'
   ```
4. **自动续录**：确认 `/api/lives` 显示 `recording: true` 且录制目录出现新的增长中 `.flv`。

### 6. 第二跳强制热更新（目标版 A -> 目标版 B）验收 FLV 挽救转 MP4
1. 将 Mock Server 切换为提供 `$WORK_DIR/pkg-b/bililive-linux-amd64.tar.gz`（`-version 0.9.102 -prerelease=false -always-update=true`）。
2. 待目标版 A 录满一段非空 FLV（15~20 秒以上）后，再次执行 `check -> download -> apply {"force_now": true}`。
3. 目标版 B 上线后核验：
   - `launcher_pid` 仍为最初的 `$OLD_PID`（多跳连续稳定托管）；
   - `sqlite3 "$WORK_DIR/native/.appdata/db/pipeline.db" "SELECT id, status, current_stage, total_stages, error_message FROM pipeline_tasks;"` 显示 `status=completed`；
   - 录制目录中生成了与被中断 FLV 同名的 `.mp4`，并使用 `ffprobe` 校验音视频流与时长有效：
     ```bash
     "$FFPROBE_BIN" -v error \
       -show_entries format=duration,size,format_name \
       -show_entries stream=codec_type,codec_name,width,height \
       -of compact "<generated.mp4>"
     ```
   - 直播间在目标版 B 上再次自动恢复录制（产出新 `.flv`）。

---

## 四、形态二：Docker 真实卷挂载热更新全链路测试

完全模拟真实生产用户的 Docker 部署方式（持久化挂载配置卷与输出卷，不修改官方基础镜像内部文件）。

### 1. 准备真实挂载卷与原版 Docker 配置
```bash
export DOCKER_WORK="$WORK_DIR/docker"
mkdir -p "$DOCKER_WORK/conf" "$DOCKER_WORK/srv"

# 拉取官方旧版镜像并提取其原版 /etc/bililive-go/config.yml
docker pull "chigusa/bililive-go:${BASE_TAG}"
docker run --rm --entrypoint cat "chigusa/bililive-go:${BASE_TAG}" \
  /etc/bililive-go/config.yml > "$DOCKER_WORK/conf/config.yml"
```
在 `$DOCKER_WORK/conf/config.yml` 中**保留旧版原有字段**（包括 `out_put_path: /srv/bililive`、`app_data_path: /srv/bililive/.appdata`、`read_only_tool_folder: /opt/bililive/tools` 以及旧特性开关），仅最小追加：
- `live_rooms` 中填入当前在线公开直播间（`is_listening: true`）
- `on_record_finished: { fix_flv_at_first: true, convert_to_mp4: true, delete_flv_after_convert: false }`
- `update: { auto_check: false, auto_download: false }`

### 2. 启动跨容器可访问的宿主机 Mock Server 与旧版容器
```bash
# Mock Server 必须绑定 0.0.0.0，且 -public-host 设为容器可解析的宿主机名（如 host.docker.internal）
"$WORK_DIR/update-mock-server" \
  -host 0.0.0.0 -port 18889 -public-host host.docker.internal \
  -prerelease=false -always-update=true \
  -package "$WORK_DIR/pkg-a/bililive-linux-amd64.tar.gz" \
  -version 0.9.101 -changelog "Docker E2E hot-update test" \
  > "$DOCKER_WORK/mock-a.log" 2>&1 &
DOCKER_MOCK_PID=$!

# 以真实用户卷挂载方式启动旧版容器
docker run -d \
  --name bgo-hotupdate-e2e \
  --add-host=host.docker.internal:host-gateway \
  -p 18081:8080 \
  -e VERSION_API_URL=http://host.docker.internal:18889/api/versions \
  -e PUID="$(id -u)" \
  -e PGID="$(id -g)" \
  -v "$DOCKER_WORK/conf:/etc/bililive-go" \
  -v "$DOCKER_WORK/srv:/srv/bililive" \
  "chigusa/bililive-go:${BASE_TAG}"
```

### 3. 容器内双跳验收与冷重启持久化检验
按与 Linux 原生相同的步骤在 `http://127.0.0.1:18081` 执行**第一跳（旧版 -> 目标版 A）**与**第二跳（目标版 A -> 目标版 B）**，并额外核验 Docker 专属指标：
1. **容器零重启原地热更新**：每跳切换后执行
   ```bash
   docker inspect bgo-hotupdate-e2e --format 'Status={{.State.Status}} RestartCount={{.RestartCount}}'
   ```
   确认 `Status=running` 且 `RestartCount=0`，`/api/info` 显示 `is_docker: "true"`、`is_launcher_managed: true`、`launcher_pid: 1`。
2. **只读镜像工具 + 可写卷协同**：确认旧镜像内置的只读工具（`/opt/bililive/tools`）继续可用，新版升级的 `node`、`biliLive-tools` 与新版本主程序二进制正确落盘到宿主机挂载卷 `$DOCKER_WORK/srv/.appdata/external_tools/`。
3. **挂载卷上产出合法 `.mp4`**：直接在宿主机 `$DOCKER_WORK/srv/` 下用 `ffprobe` 校验被中断录像转换出的 `.mp4` 完整有效，且续录新 `.flv` 持续写入。
4. **容器冷重启持久性检验**：
   ```bash
   docker restart bgo-hotupdate-e2e
   # 等待数秒后验证仍保持目标版 B，不会回退回镜像内置旧版
   curl -s http://127.0.0.1:18081/api/info | jq '{app_version, pid, is_launcher_managed, launcher_pid}'
   ```

---

## 五、收尾清理与隐私自检

1. **资源清理**：按精确 PID、容器名和端口号清理测试进程与大体积临时文件（切勿使用宽泛模式匹配命令误杀其他会话进程）：
   ```bash
   docker rm -f bgo-hotupdate-e2e 2>/dev/null || true
   kill -TERM "$OLD_PID" "$MOCK_PID" "$DOCKER_MOCK_PID" 2>/dev/null || true
   wait "$OLD_PID" "$MOCK_PID" "$DOCKER_MOCK_PID" 2>/dev/null || true
   # 若 Launcher 托管下仍有测试端口残留子进程，按精确测试端口复查并清理
   lsof -ti :18080,:18888,:18889 2>/dev/null | xargs -r kill -TERM 2>/dev/null || true
   rm -rf "$WORK_DIR"
   ```
2. **文档与代码隐私自检**（凡涉及新增/更新文档、Skill 或代码提交前必跑）：
   - 扫描待提交 diff，确认不含本机用户目录、主机名、私有内网 IP、本机工具路径或个人测试凭据/私人直播间信息；
   - 若修改了 `AGENTS.md`，运行 `make sync-agents && make check-agents` 确保全部同步文件一致。

---

## 六、标准验收报告模板

完成实测后，向用户汇报时须包含以下结构化证据：
1. **Linux 原生形态结果**：基准旧版 -> 目标版 A -> 目标版 B 切换耗时、Launcher PID 连续性、外置工具升级版本清单、`iostats.db` 迁移前后行数及 30 天接口返回、被中断 FLV 的 `pipeline_tasks` 记录与 `ffprobe` 校验输出、续录文件证据。
2. **Docker 卷挂载形态结果**：挂载路径与权限配置、`RestartCount=0` 原地切换证据、可写卷工具升级清单、配置保留与 `iostats` 接口返回、挂载卷 `.mp4` 的 `ffprobe` 输出、续录证据及 `docker restart` 冷重启版本保持证据。
3. **发现的问题与修复记录**：如实说明所有在实测中暴露的缺陷（含旧版既有行为 vs 本次代码问题）及对应修复提交。
