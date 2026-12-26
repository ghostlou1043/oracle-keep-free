# Oracle Keep Free

一个 Linux 宿主机 CPU 补充负载控制器，面向 Oracle Cloud Always Free AMD 实例，也支持 ARM64。默认**全天监测，每天累计实际达标 3 小时后停止补充负载**，不是只运行 3 小时或定时开机。使用 Go 标准库实现，Docker 非 root 运行，通过 GitHub Actions 自动测试、构建并发布 `linux/amd64` / `linux/arm64` 镜像至 GHCR。

> **不能保证实例不会被回收。** 这是有上限的负载实验工具，不是 Oracle 官方保活服务。请遵守 OCI 服务条款，优先运行有实际用途的服务，并备份数据。

## 工作方式

1. 只读挂载宿主机的 `/proc/stat`，读取两次 CPU 累计计数的差值，计算所有在线逻辑 CPU 的平均利用率。不是容器自身 CPU、`load average`，也不是单核百分比。
2. 默认每 **5 秒**采样一次；可以配置为 `30s`。5 秒对突发业务负载的响应更及时，读取一个小文件的额外开销很低。
3. 当天尚未达标时，按需逐步补充负载，默认稳态目标为 **25%**。有效采样窗口的宿主机平均 CPU **>=22%** 时，将该窗口实际时长计入当天达标时长；22% 为 OCI 20% 留出本地控制余量。自然业务负载同样计入，不要求由本工具产生。
4. 当日累计达标时长达到 **3h** 后，补充负载立即归零，但全天继续采样、更新心跳和统计自然业务，达标时长因此可能超过 3h。按 `TIME_ZONE` 的午夜进入新日，从零重新按需补足；默认立即补充，不随机等待，不使用 cron，也不重启容器来划分日期。
5. 未达标且自身补充负载为零时，宿主机已达到 22% 就不启动补充；已有补充负载时，超过目标 25% 逐步退让，达到目标 + 10 个百分点（默认 35%）立即归零。使用每个 worker 100ms 的“计算 + 休眠”占空周期，多个 worker 支持多核。默认最高只请求宿主机总容量的 50% 作为补充负载。
6. 采样失败、计数异常时清零补充负载；连续 3 次无有效采样时退出，交给 Docker 重启。收到 SIGTERM / SIGINT 时停止所有 worker、保存状态后退出。CPU 在线数量变化时退出，由 Docker 重启重新初始化。

**3h 是实际达标预算，不是补充负载的运行时间上限。** 收敛过程、CPU 配额限制和对业务的退让可能使补充运行超过 3h；如果自然业务已完成预算则提前停止补充。预算未完成也不会无限加负载，仍受最大负载与 worker 上限约束。

只累计有效相邻采样之间的实际时间，不按固定采样次数估算。采样失败、停机间隔、过长窗口（超过 `2 × CHECK_INTERVAL`）、时钟回拨或重叠窗口不计达标；跨午夜的窗口不计达标时长，但监测时长和补充负载时长按日期拆分统计。统计反映**本地采样窗口时长**，不代表每个瞬时秒的 CPU 都达标，更不等同于 OCI 的第 95 百分位。

**25% 是稳态目标，不是精确下限或上限。** 默认控制死区为 ±0.5 个百分点，存在采样延迟、调度误差和收敛过程。控制器采用增量反馈，不会因将自身负载也采样进去而每次反复启动/停止；worker 占空比是负载请求，不是保证得到的 CPU 时间。突发负载、CPU quota/cpuset、其它进程竞争或虚拟机调度限制可能使目标无法达到。

CPU 忙碌时间包括 user/nice/system/irq/softirq，idle/iowait/steal 不计为本机计算；guest/guest_nice 已包含在 user/nice 中，不重复累加。这个本地口径**不等同于 OCI 的 `CpuUtilization` 指标**。

## Oracle 规则与 AMD 注意事项

[Oracle 官方 Always Free 文档](https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm)说明：在 **7 天**内，CPU 利用率的 **第 95 百分位低于 20%**、网络利用率低于 20%，且内存利用率低于 20%（内存条件仅适用于 A1）时，实例可能被判定闲置并回收。规则可能调整，应以官方文档与账户通知为准。

默认目标 25%、达标门槛 22% 和每日 3h 都是本地实验参数，不是“达到这些数字就永不回收”的承诺。每日累计 3h 不能证明 OCI 的 7 天第 95 百分位已达标。无需也不会刻意制造网络流量或占满内存。

`VM.Standard.E2.1.Micro` 的基础配额仅 **1/8 OCPU**，具有额外 CPU 使用能力。虚拟机内逻辑 CPU 平均值与云端配额/突发调度口径不一定一致；长期补充负载可能受限制并影响真实业务响应。请在 OCI 控制台核对实际 `CpuUtilization`，至少观察完整的 7 天窗口，而不是只看项目日志。不要为了追求数值无限提升负载。

## 1. 在 GitHub 构建镜像

本项目仓库为 [ghostlou1043/oracle-keep-free](https://github.com/ghostlou1043/oracle-keep-free)，默认分支使用 `main`。首次上传命令如下；Fork 后请替换远程地址。

```bash
git init
git add .
git commit -m "Initial CPU keepalive controller"
git branch -M main
git remote add origin https://github.com/ghostlou1043/oracle-keep-free.git
git push -u origin main
```

在仓库 **Actions** 中确认工作流运行。流程先运行单元测试、race 检测、`go vet` 和两种 Linux 架构的交叉编译，再用 Buildx 构建并发布多架构镜像。

- 本仓库镜像地址：`ghcr.io/ghostlou1043/oracle-keep-free:latest`；Fork 后工作流自动使用对应的小写用户名与仓库名。
- 推送默认分支产生 `latest` 和 `sha-...` 标签；其他受支持分支产生 SHA 标签。
- 推送版本标签（例如 `git tag v1.0.0 && git push origin v1.0.0`）产生 `1.0.0`、`1.0` 和 SHA 标签；不会把版本标签构建自动设为 `latest`。
- 支持手动 **Run workflow**。PR 只测试/构建，不登录、不推送镜像。
- 使用仓库自动提供的 `GITHUB_TOKEN`，无需 Docker Hub 账号或自定义 Secret；须允许 Actions 和工作流的 package 写入权限。

首次发布后，在 GitHub **Packages → 镜像包 → Package settings → Change visibility** 将镜像设为 **Public**，服务器才能匿名拉取。镜像包默认可能为 Private；私有包需在服务器使用具备 `read:packages` 的令牌登录 GHCR。若 `latest` 不存在，请检查默认分支名称、工作流运行结果和包权限。

## 2. 在 Oracle Linux 宿主机部署

要求：Linux、Docker Engine、Docker Compose v2。应直接部署在目标实例的 Docker Engine 上；Docker Desktop、嵌套容器或被虚拟化的 `/proc/stat` 可能只反映中间 VM，而不是目标 OCI 实例。

将 `compose.yaml` 和 `.env.example` 放在服务器同一目录：

```bash
cp .env.example .env
# 本仓库镜像地址已预填；Fork 或使用版本标签时请调整 KEEPALIVE_IMAGE
nano .env
docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs --tail=50 -f
```

Docker 会自动选择 amd64 或 arm64，不需要在 Compose 中硬编码 `platform`。服务会在 Docker 守护进程重启后恢复（除非手动停止）；请确保 Docker 开机启动。

如果想每 30 秒检查一次，把 `.env` 的 `CHECK_INTERVAL` 改为 `30s`；默认 `STATE_SAVE_INTERVAL=30s` 仍有效。采样周期超过 30 秒时，必须同时提高保存周期，使其不小于采样周期且不超过 `1h`。修改环境变量后执行：

```bash
docker compose up -d --force-recreate
```

更新镜像：`docker compose pull && docker compose up -d`。停止并移除服务：`docker compose down`，默认保留持久卷与每日历史。**不要随便使用 `docker compose down -v`：它会删除持久卷，丢失历史与当天已保存进度。**

### 不用 Compose

本仓库的运行示例（Fork 后请替换镜像地址）：

```bash
docker run -d --name oracle-keep-free --restart unless-stopped \
  --read-only --network none --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --pids-limit 512 --memory 128m --cpu-shares 128 \
  --mount type=bind,source=/proc/stat,target=/host/proc/stat,readonly \
  --mount type=volume,source=oracle-keep-free-data,target=/var/lib/keepalive \
  --tmpfs /run/keepalive:rw,noexec,nosuid,size=1m,mode=1777 \
  -e TARGET_CPU_PERCENT=25 -e CHECK_INTERVAL=5s \
  -e DAILY_QUALIFIED_DURATION=3h -e QUALIFY_CPU_PERCENT=22 \
  -e TIME_ZONE=UTC -e STATE_SAVE_INTERVAL=30s \
  --log-opt max-size=10m --log-opt max-file=3 \
  ghcr.io/ghostlou1043/oracle-keep-free:latest
```

## 配置

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `TARGET_CPU_PERCENT` | `25` | 宿主机整体目标百分比，范围 `(0,100]`，且必须 `>= QUALIFY_CPU_PERCENT + 1` |
| `DAILY_QUALIFIED_DURATION` | `3h` | 每个本地日历日累计实际达标预算，范围 `1m`–`23h` |
| `QUALIFY_CPU_PERCENT` | `22` | 采样窗口平均 CPU 达标门槛，范围 `(20,99]` |
| `TIME_ZONE` | `UTC` | IANA 日历时区，例如 `Asia/Shanghai`；Go 内嵌 tzdata，scratch 镜像不依赖系统时区文件，不使用 `TZ` |
| `STATE_PATH` | `/var/lib/keepalive/state.json` | 持久化状态 JSON，必须位于可写持久目录 |
| `STATE_SAVE_INTERVAL` | `30s` | 状态保存周期，必须 `>= CHECK_INTERVAL` 且 `<=1h` |
| `CHECK_INTERVAL` | `5s` | 采样周期，范围 `1s`–`1m`；`30s` 也支持 |
| `LOG_INTERVAL` | `30s` | 日志周期，范围 `1s`–`1h`；实际输出不快于采样周期 |
| `MAX_LOAD_PERCENT` | `50` | 请求的额外宿主机 CPU 容量上限，范围 `(0,100]`，不是总 CPU 上限 |
| `DUTY_CYCLE` | `100ms` | worker 占空周期，范围 `20ms`–`1s` |
| `MAX_WORKERS` | `0` | `0` 表示自动（在线逻辑 CPU 数，最多 128）；也可指定 `1`–`128` |
| `CPU_STAT_PATH` | `/host/proc/stat` | 容器内读取统计的路径 |
| `HEARTBEAT_PATH` | `/run/keepalive/heartbeat` | 健康检查时间戳，需可写目录 |

上述预算与控制参数（包括 `MAX_WORKERS`）已在 Compose 中映射；统计与心跳路径固定于容器挂载路径。修改 `STATE_PATH` 时仍须位于 `/var/lib/keepalive` 持久卷内，或自行配置其它可写持久挂载。worker 不足时还会将额外负载上限收缩至 worker 数 / 宿主机逻辑 CPU 数。不要将 `--cpus=0.25` 当作全机 25%：Docker CPU quota 单位是一颗逻辑 CPU 的容量，而且容易限制控制器无法达到目标。

## 每日状态与持久化

状态 JSON 保留最近 8 个日历日内实际采样的记录；未观测日不会伪造为达标。默认每 30 秒原子保存（同步临时文件、替换后在 Linux 同步父目录），当天目标完成、跨日以及正常退出时也立即保存。Compose 将 named volume `keepalive-data` 挂载到 `/var/lib/keepalive`；镜像预建 UID/GID `65532`、权限 `0750` 的目录，让初始持久卷可由非 root 进程写入。心跳仍放在 tmpfs，与预算持久化分开。

突然断电或强制终止可能丢失尚未保存的进度。正常 I/O 条件下通常约为一个 `STATE_SAVE_INTERVAL`；保存由采样触发，采样周期和调度延迟可能延长这个窗口。重启后保守少计，不把停机时间补算为达标。磁盘错误等故障可能导致更多进度无法保存，应关注错误日志。

状态损坏或保存的时区/达标门槛与当前配置不匹配时，控制器 **fail closed（不继续补充负载）**，不会自动清空历史重来。请先停止服务、备份状态文件，再人工检查维护；改 `TIME_ZONE` 或 `QUALIFY_CPU_PERCENT` 前也应备份并规划历史处理，不要用删除卷或状态文件当作自动修复方式。

已有数据卷或自定义宿主目录不会自动修改所有者；若启动时报权限错误，请停止服务，由管理员核对该数据目录的所有者和写权限，确保 UID/GID `65532` 可写，而不是把容器改成特权或 root 运行。

查看磁盘上最近保存的状态：

```bash
docker compose exec keepalive /keepalive status
# 不用 Compose 时：docker exec oracle-keep-free /keepalive status
```

`status` 输出当天各项时长（seconds）、`goal_met`、`clock_behind`、`last_sample_end` 和 `history`。它读取磁盘，不向正在运行的控制器查询，因此可能有一个保存周期的延迟；`clock_behind` 用于提示当前时钟落后于已保存采样时间，时钟回拨不会信用重复窗口。请结合采样日志判断当前情况。

## 日志与健康检查

日志是 JSON，例如（示意）：

```json
{"level":"INFO","msg":"CPU sample","host_cpu_percent":24.8,"target_percent":25,"requested_extra_percent":20.1,"load_limited":false,"mode":"supplementing","day":"2026-12-26","qualify_percent":22,"qualified_seconds":7200,"remaining_seconds":3600,"monitored_seconds":8000,"supplemental_seconds":7500,"goal_met":false}
```

- `host_cpu_percent`：刚结束的采样窗口内宿主机平均值。
- `requested_extra_percent`：下一阶段请求的额外全机容量，不是已经实际消耗的 CPU。
- `load_limited=true`：控制器已经请求上限，测量仍低于目标。检查配额、调度竞争或 worker 数，而不是无条件增加上限。
- `qualified_seconds` / `remaining_seconds`：当天已观测达标时长 / 距预算所差时长。
- `monitored_seconds`：当天有效计时采样窗口的总时长。
- `supplemental_seconds`：当天请求非零补充负载的窗口时长，不是进程实际消耗的 CPU 秒数。
- `mode`：`supplementing` 正在补负载、`natural_load` 自然业务已达门槛、`budget_complete` 当日预算完成、`yielding` 退让、`accounting_paused` 时间窗口不可信、`clock_behind` 时钟落后于统计高水位。

进入新日时，若前一个观测日仍未完成预算，会记录 `previous daily goal not reached` 警告。它不会自动提高负载上限或追补未观测的停机时间。

每个有效采样都会更新心跳；健康检查接受的最大年龄为 `3 × CHECK_INTERVAL + 5s`。初始心跳用于启动宽限；只有控制循环和心跳正常才会持续健康，**健康不代表目标已经达成**。

```bash
docker compose exec keepalive /keepalive healthcheck
```

读统计失败时立即停止补充负载；短暂失败后重新建立采样基线，可以自动恢复；连续 3 次无有效采样时进程退出并由 Docker 重启。**Docker 的 `restart: unless-stopped` 不会仅因 unhealthy 自动重启**。请监控健康状态、重启次数和错误日志；持续故障应修复挂载而不是任其循环重启。

## 安全与限制

- 无网络监听、端口映射、外部请求；不需要 `privileged`、宿主 PID 命名空间或 Docker socket。
- scratch 镜像、不含 shell，UID/GID `65532`，只读 rootfs；只有心跳 tmpfs 与 `/var/lib/keepalive` 状态持久卷可写。
- 仅挂载 `/proc/stat` 单文件，不暴露完整宿主 `/proc`。
- Compose 为 128MiB 内存、512 个 PID 和低 CPU shares（128），并轮转日志。PID 配额也统计 Go 的操作系统线程，因此为最多 128 个 worker 留出线程与健康检查余量。CPU shares 仅在竞争时起相对权重作用，不是绝对资源限制，也不能保证业务不受影响。
- 只运行一个副本：多个控制器会互相影响，增加资源消耗。
- Linux 必须提供真实、可读的 CPU 统计。挂载不存在时 Compose 会失败，而不是静默创建目录或退回测量容器。
- 宿主机本来超过目标时，本工具无法降低业务 CPU；运行会额外消耗计算资源与能源，请按需停止。

## 本地开发

要求 Go 1.23+，纯标准库、无第三方 Go 依赖：

```bash
gofmt -w cmd internal
go test -race ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o keepalive-amd64 ./cmd/keepalive
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o keepalive-arm64 ./cmd/keepalive
docker buildx build --platform linux/amd64,linux/arm64 -t ghcr.io/ghostlou1043/oracle-keep-free:test --push .
```

Windows/macOS 可运行单元测试和 Linux 交叉编译，但控制器只支持 Linux 运行。若在 Linux 裸机开发，请先准备可写的持久状态目录，再设置 `CPU_STAT_PATH=/proc/stat HEARTBEAT_PATH=/tmp/oracle-keep-free-heartbeat STATE_PATH=/你的持久目录/state.json go run ./cmd/keepalive`；这会产生真实 CPU 负载，使用 Ctrl+C 停止。
