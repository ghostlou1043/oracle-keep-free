# Oracle Keep Free

一个 Linux 宿主机 CPU 补充负载控制器，面向 Oracle Cloud Always Free AMD 实例，也支持 ARM64。默认**全天监测，每天累计本地代理达标 3 小时后停止补充负载**，不是固定负载、只运行 3 小时或定时开机。使用 Go 标准库实现，Docker 非 root 运行，通过 GitHub Actions 自动测试、构建并发布 `linux/amd64` / `linux/arm64` 镜像至 GHCR。

> **不能保证实例不会被回收。** 这是有上限的负载实验工具，不是 Oracle 官方保活服务。请遵守 OCI 服务条款，优先运行有实际用途的服务，并备份数据。

## 工作方式

1. 只读挂载宿主机的 `/proc/stat`，读取两次 CPU 累计计数的差值，计算所有在线逻辑 CPU 的平均 **non_idle（非 idle）百分比：`100 - idle%`，即 `(1-id)`**。不是容器自身 CPU、`load average`，也不是单核百分比。控制目标、达标门槛和每日预算全部使用固定指标 `cpu_metric=non_idle`。
2. 默认每 **5 秒**采样一次；可以配置为 `30s`。5 秒对突发业务负载的响应更及时，读取一个小文件的额外开销很低。
3. 当天尚未完成预算时，按需逐步补充负载，默认稳态目标为 **non_idle 10%**。有效采样窗口的宿主机平均 non_idle **>=8%** 时，将该窗口实际时长计入当天本地指标达标时长。10% / 8% / 最大补充 15% 只是保留的安全实验起点，不能当成 OCI 已超过 20%。该指标包含实际 busy、steal、iowait，不要求由本工具或真实业务产生。
4. 当日累计达标时长达到 **3h** 后，补充负载立即归零，但全天继续采样、更新心跳和统计 non_idle，达标时长因此可能超过 3h。按 `TIME_ZONE` 的午夜进入新日，从零重新按需补足；默认立即补充，不随机等待，不使用 cron，也不重启容器来划分日期。
5. 尚需补足预算且自身补充负载为零时，non_idle 已达到本地门槛 8% 就不启动补充；已有补充负载时，**严格高于目标就逐步减载，等于目标维持、不增加，只有低于目标超过死区才加载**。达到立即退让阈值时清零。`YIELD_CPU_PERCENT=0` 自动计算阈值，默认目标 10% 对应 15%；非零可指定全机 non_idle 阈值，必须高于目标且不超过 100%。使用每个 worker 100ms 的“计算 + 休眠”占空周期，多个 worker 支持多核。默认最高只请求宿主机总容量的 15% 作为补充负载。
6. 采样失败、计数异常时清零补充负载；连续 3 次无有效采样时退出，交给 Docker 重启。收到 SIGTERM / SIGINT 时停止所有 worker、保存状态后退出。CPU 在线数量变化时退出，由 Docker 重启重新初始化。
7. `CALIBRATION_MODE=true` 仅用于临时校准：继续统计每日时长，但忽略每日 3h 预算完成后的停载，避免当日已 `budget_complete` 时无法试验。它不绕过时钟异常、采样失败、立即退让、最大负载或 worker 上限。找好参数后设回 `false`，恢复每天累计 3h 后停载。

**3h 是选定 non_idle 指标的实际窗口达标预算，不是补充负载的运行时间上限。** 收敛过程、CPU 配额限制和对业务的退让可能使补充运行超过 3h；如果无补载的 non_idle 已完成预算则提前停止补充。预算未完成也不会无限加负载，仍受最大负载与 worker 上限约束。

只累计有效相邻采样之间的实际时间，不按固定采样次数估算。采样失败、停机间隔、过长窗口（超过 `2 × CHECK_INTERVAL`）、时钟回拨或重叠窗口不计达标；跨午夜的窗口不计达标时长，但监测时长和补充负载时长按日期拆分统计。统计反映**本地采样窗口时长**，不代表每个瞬时秒的 CPU 都达标，更不等同于 OCI 的第 95 百分位。

**目标是本地 non_idle 稳态目标，不是精确下限或天花板，也不是云端达标证明。** 加载死区为目标值的 5%，最多 0.5 个百分点；只用于低于目标时是否加载，不是正负对称死区：超目标 0.1 个百分点也减载，等于目标不会为了制造振荡主动降载。每个有效采样最多增加 **2 个百分点**的额外全机负载，渐进启动以减少突然补载引起的 steal 大幅突发；此限制固定，不新增环境变量。默认 5 秒采样存在响应延迟，加上业务波动、调度误差和收敛过程，不能保证瞬时严格不超目标。控制器只能降低或停止自己的 worker，不能降低其它服务、外部 steal 或 iowait。worker 占空比是负载请求，不是保证得到的 CPU 时间；quota/cpuset、进程竞争或虚拟机调度限制也可能使目标无法达到。

实际忙碌时间 busy 包括 user/nice/system/irq/softirq，单独记录为 `host_busy_percent`；guest/guest_nice 已包含在 user/nice 中，不重复累加。**non_idle = busy + steal + iowait = 100 - idle%**；steal、iowait 不代表本机实际计算，但按用户指定的 `(1-id)` 口径计入控制和达标。旧版只用 busy，排除了 steal/iowait，不能继续沿用旧门槛或旧状态。本口径**不等同于 OCI `CpuUtilization`**，也不能把 busy + steal 虚构为云端 CPU。gopsutil / Komari 默认利用率会扣除 iowait，因此与它们也不保证一模一样。

## Oracle 规则与 AMD 注意事项

[Oracle 官方 Always Free 文档](https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm)说明：在 **7 天**内，CPU 利用率的 **第 95 百分位低于 20%**、网络利用率低于 20%，且内存利用率低于 20%（内存条件仅适用于 A1）时，实例可能被判定闲置并回收。规则可能调整，应以官方文档与账户通知为准。

默认目标 10%、本地代理门槛 8%、最大补充 15% 和每日 3h 都是实验参数，不是“达到这些数字就永不回收”的承诺。每日累计 3h 不能证明 OCI 的 7 天第 95 百分位已达标。无需也不会刻意制造网络流量或占满内存。真实业务负载若已满足云端条件，无需使用本工具。

`VM.Standard.E2.1.Micro` 的基础配额仅 **1/8 OCPU**，具有额外 CPU 使用能力。虚拟机内逻辑 CPU 平均值与云端配额/突发调度口径不一定一致；长期补充负载可能受限制并影响真实业务响应。请在 OCI 控制台核对实际 `CpuUtilization`，至少观察完整的 7 天窗口，而不是只看项目日志。不要为了追求数值无限提升负载。

### 希望 `(1-id)` 约 25%：明确配置

以下配置以 non_idle 为准，保留服务器的 `Asia/Shanghai` 日历日，并以每天累计 3h 为预算。默认文件仍保留 10/8/15 的安全实验起点；希望 25% 时必须显式改为以下完整变量：

**环境变量必须使用完整名称。`TARGET`、`QUALIFY`、`YIELD` 只是此前交流中不严谨的缩写，不是受支持的变量名，也没有配置别名。** 正确名称分别为 `TARGET_CPU_PERCENT`、`QUALIFY_CPU_PERCENT`、`YIELD_CPU_PERCENT`；末尾的 `PERCENT` 必须完整拼写。

```dotenv
TARGET_CPU_PERCENT=25
QUALIFY_CPU_PERCENT=22
MAX_LOAD_PERCENT=25
YIELD_CPU_PERCENT=30
CALIBRATION_MODE=false
TIME_ZONE=Asia/Shanghai
DAILY_QUALIFIED_DURATION=3h
STATE_PATH=/var/lib/keepalive/nonidle-t25-q22.json
```

`MAX_LOAD_PERCENT=25` 只是请求上限，不是固定烧 25%；原来的最大补充 15% 在 steal 很低时可能不足以让全机 non_idle 达到 25%。已有补载且 idle <75%（non_idle >25%）就逐步减载；idle =75% 时不增加；idle <=70%（non_idle >=30%）立即清零。若自己已零载且 non_idle >=22%，不启动补载，因为选定指标已足够，不表示真实计算或 OCI 已达标。

例如 idle 74%、busy 3%、steal 23%、iowait 0% → non_idle 26%，开始减载；idle 30%、busy 25%、steal 45%、iowait 0% → non_idle 70%，属于大幅突发，立即清零。后者即使日志 busy 仍是 25%，也不是本工具应继续维持补载的理由。

### 不接 OCI API：新指标下重新实测校准

本工具不访问 OCI API；用户到控制台手动核对对应时间窗口的 `CpuUtilization`。不能从旧的 busy 25% 对应云端 65% / 80% 等历史值按线性比例折算新目标。指标已经改变，旧 busy 门槛 8% 等不能直接当作新口径校准结果；基础配额、突发调度、业务与采样口径均可能变化。

1. 如需探索低目标，可用下面**尚未验证的新 non_idle 安全试验起点**，不是上面 25% 正常配置，也不是套用旧 busy 校准结论（保留服务器当前 `TIME_ZONE=Asia/Shanghai`；不要因试验改时区）：

   ```dotenv
   TARGET_CPU_PERCENT=10
   QUALIFY_CPU_PERCENT=8
   MAX_LOAD_PERCENT=15
   YIELD_CPU_PERCENT=0
   CALIBRATION_MODE=true
   TIME_ZONE=Asia/Shanghai
   STATE_PATH=/var/lib/keepalive/nonidle-calibration-t10-q8.json
   ```

2. 每组参数观察 **10–15 分钟且至少几轮 OCI 指标更新**，只对照本次试验的时间窗口，不使用旧历史数据。先分别实测本地 non_idle 接近 `QUALIFY_CPU_PERCENT` 和接近 `TARGET_CPU_PERCENT` 时，对应云端 CPU 都 **>20%**；只测目标点不够，本地资格门槛可能更低。这仍只是对应窗口的校准，不是 OCI/P95 保证。
3. 云端太高可按目标 **10 → 8 → 6** 下调；云端低于 20% 可按 **10 → 11 → 12** 上调。每次只改 1–2 个百分点，小数也可用；每步都重新实测，兼顾真实业务响应，不无限加负载。`QUALIFY_CPU_PERCENT` 建议目标的 **80%–90%**，且必须严格小于目标；例如目标 8、门槛 6.5。
4. 每次修改 `QUALIFY_CPU_PERCENT` 或 `TIME_ZONE`，必须换未使用过的新 `STATE_PATH`，如 `/var/lib/keepalive/nonidle-calibration-t8-q6_5.json`；后续再次修改时用新的名称或后缀。保留原 `state.json`、全部旧试验文件和持久卷。指标升级也必须换新路径，旧 v1 busy 状态不静默迁移。仅修改目标、最大负载、退让阈值或校准模式，且门槛/时区不变时，不需要换路径。状态严格检查指标、门槛与时区，不会自动 reset。
5. 找好并验证参数后，将 `CALIBRATION_MODE=false`，重建容器恢复每日 3h 预算停载；门槛与时区不变可继续使用该试验状态路径，当天已经完成预算则会停止补充。后续仍需核对完整 7 天云端窗口；本地 `qualified` 与 `goal_met` 均不能证明 OCI 已达标，更不能保证不回收。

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

停止并移除服务：`docker compose down`，默认保留持久卷与每日历史。**不要使用 `docker compose down -v` 或删除卷来升级/校准：它会丢失历史与当天已保存进度。**

### 已部署服务器升级（旧 busy 指标 / 旧配置 25 / 22 / 50）

镜像默认值**不会覆盖**服务器 `.env`（或自定义 `user.env`）显式设置的目标或旧 `STATE_PATH`；必须同时更新仓库的 Compose 和服务器实际使用的环境文件。先等待本次提交的 **GitHub Actions 成功构建并发布镜像**，再拉取镜像；以下命令不表示镜像已经构建。命令需在服务器**实际已有的项目目录**执行，不要新建目录或更换卷名：

```bash
cd /你的实际项目目录/oracle-keep-free  # 替换为服务器现有目录
sudo git pull --ff-only
sudo nano .env  # 不用 .env.example 覆盖已有配置；使用 user.env 时编辑该文件
# 希望 non_idle 25%：TARGET_CPU_PERCENT=25、QUALIFY_CPU_PERCENT=22、MAX_LOAD_PERCENT=25
# YIELD_CPU_PERCENT=30、CALIBRATION_MODE=false、DAILY_QUALIFIED_DURATION=3h
# 保持 TIME_ZONE=Asia/Shanghai；即使门槛仍为 22，busy -> non_idle 也必须换新状态路径：
# STATE_PATH=/var/lib/keepalive/nonidle-t25-q22.json
sudo docker compose config --quiet
sudo docker compose pull
sudo docker compose up -d --force-recreate
sudo docker compose logs --tail=100 -f
# 另开终端，在同一项目目录执行：
sudo docker compose ps
sudo docker compose exec keepalive /keepalive status
```

新默认 `STATE_PATH` 是 `/var/lib/keepalive/state-nonidle.json`，不是自动迁移旧状态的机制；显式指向旧文件的环境变量必须人工改为未使用过的新文件，保留旧 `state.json` 和所有历史。新状态 JSON 为 `"version":2`、`"cpu_metric":"non_idle"`；读取旧 v1 busy 文件会 fail closed。继续使用原持久卷或整个宿主数据目录，不能只 bind 一个状态文件：保存需要在同目录创建临时文件并原子替换，而且多个指标/门槛状态应能并存。目录 bind 示例为 `./data:/var/lib/keepalive`，需先核对 UID/GID `65532` 的写权限，不删除旧文件/目录/卷。

使用 `user.env` 的部署，校验、拉取、重建、日志和状态命令均应沿用 `sudo docker compose --env-file user.env ...`，不要漏掉该参数而读取另一份环境配置。若 `git pull --ff-only` 因本地修改失败，先检查并保留已有配置，不强制覆盖。若选择低目标校准方案，按上一节新口径重新实测；找到参数后改回 `CALIBRATION_MODE=false` 并再次 `up -d --force-recreate`。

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
  -e TARGET_CPU_PERCENT=10 -e CHECK_INTERVAL=5s \
  -e DAILY_QUALIFIED_DURATION=3h -e QUALIFY_CPU_PERCENT=8 \
  -e MAX_LOAD_PERCENT=15 -e YIELD_CPU_PERCENT=0 \
  -e CALIBRATION_MODE=false \
  -e TIME_ZONE=UTC -e STATE_SAVE_INTERVAL=30s \
  --log-opt max-size=10m --log-opt max-file=3 \
  ghcr.io/ghostlou1043/oracle-keep-free:latest
```

## 配置

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `TARGET_CPU_PERCENT` | `10` | 本地宿主机整体 non_idle（100-idle%）目标，范围 `(0,100]`，必须 `> QUALIFY_CPU_PERCENT`；支持小数 |
| `DAILY_QUALIFIED_DURATION` | `3h` | 每个本地日历日累计实际达标预算，范围 `1m`–`23h` |
| `QUALIFY_CPU_PERCENT` | `8` | 本地采样窗口平均 non_idle 门槛，范围 `(0,100]`，必须 `< TARGET_CPU_PERCENT`；支持小数，不代表实际计算或云端达标 |
| `CALIBRATION_MODE` | `false` | `true` 仅临时校准：忽略每日预算停载但仍统计，不绕过时钟/采样安全检查、退让与负载上限；正常运行须设回 `false` |
| `TIME_ZONE` | `UTC` | IANA 日历时区，例如 `Asia/Shanghai`；Go 内嵌 tzdata，scratch 镜像不依赖系统时区文件，不使用 `TZ` |
| `STATE_PATH` | `/var/lib/keepalive/state-nonidle.json` | version 2 / non_idle 持久化状态 JSON，必须位于可写持久目录；旧 v1 busy 状态不迁移 |
| `STATE_SAVE_INTERVAL` | `30s` | 状态保存周期，必须 `>= CHECK_INTERVAL` 且 `<=1h` |
| `CHECK_INTERVAL` | `5s` | 采样周期，范围 `1s`–`1m`；`30s` 也支持 |
| `LOG_INTERVAL` | `30s` | 日志周期，范围 `1s`–`1h`；实际输出不快于采样周期 |
| `MAX_LOAD_PERCENT` | `15` | 请求的额外本地宿主机 CPU 容量上限，范围 `(0,100]`，支持小数，不是总 CPU 上限 |
| `YIELD_CPU_PERCENT` | `0` | `0` 自动计算立即清零补负载的全机 non_idle 阈值；非零须 `> TARGET_CPU_PERCENT` 且 `<=100`，支持小数 |
| `DUTY_CYCLE` | `100ms` | worker 占空周期，范围 `20ms`–`1s` |
| `MAX_WORKERS` | `0` | `0` 表示自动（在线逻辑 CPU 数，最多 128）；也可指定 `1`–`128` |
| `CPU_STAT_PATH` | `/host/proc/stat` | 容器内读取统计的路径 |
| `HEARTBEAT_PATH` | `/run/keepalive/heartbeat` | 健康检查时间戳，需可写目录 |

上述预算与控制参数（包括 `MAX_WORKERS`）已在 Compose 中映射；统计与心跳路径固定于容器挂载路径。修改 `STATE_PATH` 时仍须位于 `/var/lib/keepalive` 持久卷内，或自行配置其它可写持久挂载。worker 不足时还会将额外负载上限收缩至 worker 数 / 宿主机逻辑 CPU 数。不要将 `--cpus=0.25` 当作全机 25%：Docker CPU quota 单位是一颗逻辑 CPU 的容量，而且容易限制控制器无法达到目标。

`YIELD_CPU_PERCENT=0` 的自动阈值为 `min(100, TARGET_CPU_PERCENT + max(2, min(10, TARGET_CPU_PERCENT * 0.5)))`，公式增量单位是**百分点**：`TARGET_CPU_PERCENT=10` → 阈值 15%，`TARGET_CPU_PERCENT=8` → 阈值 12%，`TARGET_CPU_PERCENT=25` → 阈值 35%。25% 目标的配置显式指定 `YIELD_CPU_PERCENT=30`，不采用自动 35%。它与 `MAX_LOAD_PERCENT` 不同：前者根据采样的全机 non_idle 决定立即清零，后者限制请求的额外负载；严格超过 `TARGET_CPU_PERCENT` 但未到立即退让阈值仍逐渐减载。steal/iowait 无单独阈值，但已计入 non_idle，因此足以推高该值并触发减载/清零。

## 每日状态与持久化

状态 JSON 保留最近 8 个日历日内实际采样的记录；未观测日不会伪造为达标。默认每 30 秒原子保存（同步临时文件、替换后在 Linux 同步父目录），当天目标完成、跨日以及正常退出时也立即保存。Compose 将 named volume `keepalive-data` 挂载到 `/var/lib/keepalive`；镜像预建 UID/GID `65532`、权限 `0750` 的目录，让初始持久卷可由非 root 进程写入。心跳仍放在 tmpfs，与预算持久化分开。

突然断电或强制终止可能丢失尚未保存的进度。正常 I/O 条件下通常约为一个 `STATE_SAVE_INTERVAL`；保存由采样触发，采样周期和调度延迟可能延长这个窗口。重启后保守少计，不把停机时间补算为达标。磁盘错误等故障可能导致更多进度无法保存，应关注错误日志。

状态 JSON 记录固定的 `"cpu_metric":"non_idle"`，schema 的 `"version"` 为 2。状态损坏、旧 v1 busy schema、指标不匹配，或保存的时区/达标门槛与当前配置不匹配时，控制器 **fail closed（不继续补充负载）**，不会自动清空历史或静默迁移旧 busy 时长。请先停止服务、备份状态文件，再人工检查维护；指标升级、每次改 `TIME_ZONE` 或 `QUALIFY_CPU_PERCENT` 必须指定新的 `STATE_PATH`，保留旧文件与持久卷，不用删除卷或状态文件当作自动修复方式。仅修改 `TARGET_CPU_PERCENT`、`MAX_LOAD_PERCENT`、`YIELD_CPU_PERCENT` 或 `CALIBRATION_MODE`，且指标、门槛和时区不变时无需换路径。

已有数据卷或自定义宿主目录不会自动修改所有者；若启动时报权限错误，请停止服务，由管理员核对该数据目录的所有者和写权限，确保 UID/GID `65532` 可写，而不是把容器改成特权或 root 运行。

查看磁盘上最近保存的状态：

```bash
docker compose exec keepalive /keepalive status
# 不用 Compose 时：docker exec oracle-keep-free /keepalive status
```

`status` 输出包含 `cpu_metric=non_idle`、`calibration_mode`（`true` / `false`），以及当天各项时长（seconds）、`goal_met`、`clock_behind`、`last_sample_end` 和 `history`。`qualified` 与 `goal_met` 只代表选定 non_idle 指标的本地窗口/预算，steal/iowait 也会计入，不代表真实计算、cloud/OCI 已达标或 7 天 P95 保证；校准模式下预算可已完成但仍补载。它读取磁盘，不向正在运行的控制器查询，因此可能有一个保存周期的延迟；`clock_behind` 用于提示当前时钟落后于已保存采样时间，时钟回拨不会信用重复窗口。请结合采样日志判断当前情况。

## 日志与健康检查

日志是 JSON，例如（示意）：

```json
{"level":"INFO","msg":"CPU sample","cpu_metric":"non_idle","host_cpu_percent":26,"host_non_idle_percent":26,"host_busy_percent":3,"host_steal_percent":23,"host_iowait_percent":0,"host_idle_percent":74,"target_percent":25,"requested_extra_percent":2,"load_limited":false,"mode":"yielding","day":"2026-12-26","qualify_percent":22,"qualified_seconds":7200,"remaining_seconds":3600,"monitored_seconds":8000,"supplemental_seconds":7500,"goal_met":false}
```

- `cpu_metric`：固定为 `non_idle`，同时用于控制、资格门槛和每日预算。
- `host_cpu_percent` / `host_non_idle_percent`：相同的新指标，刚结束采样窗口的宿主机 non_idle（100-idle%），不是旧版 busy。
- `host_busy_percent`：实际 busy（user/nice/system/irq/softirq），不含 steal/iowait，单独用于诊断。
- `host_steal_percent` / `host_iowait_percent` / `host_idle_percent`：同一窗口的 steal、I/O 等待、空闲百分比。保留 st/wa/id 诊断；前两者计入 non_idle，不代表真实计算，也不能直接当作云端利用率。
- `requested_extra_percent`：下一阶段请求的额外全机容量，不是已经实际消耗的 CPU。
- `load_limited=true`：控制器已经请求上限，测量仍低于目标。检查配额、调度竞争或 worker 数，而不是无条件增加上限。
- `qualified_seconds` / `remaining_seconds`：当天已观测本地代理达标时长 / 距预算所差时长，不代表 OCI 已达标。
- `monitored_seconds`：当天有效计时采样窗口的总时长。
- `supplemental_seconds`：当天请求非零补充负载的窗口时长，不是进程实际消耗的 CPU 秒数。
- `mode`：`supplementing` 正在补负载、`sufficient_load` 选定指标已达门槛且不启动补载（不一定是自然业务 busy）、`budget_complete` 当日预算完成、`yielding` 减载/退让（可能仍有非零补载；到 `YIELD_CPU_PERCENT` 指定或自动计算的阈值才立即清零）、`accounting_paused` 时间窗口不可信、`clock_behind` 时钟落后于统计高水位。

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
- 宿主机本来超过目标时，本工具无法降低其它业务、steal 或 iowait，只能停止自己的补载；默认 5 秒采样延迟和外部波动使目标不可能成为严格天花板。运行会额外消耗计算资源与能源，请按需停止。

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

Windows/macOS 可运行单元测试和 Linux 交叉编译，但控制器只支持 Linux 运行。若在 Linux 裸机开发，请先准备可写的持久状态目录，再设置 `CPU_STAT_PATH=/proc/stat HEARTBEAT_PATH=/tmp/oracle-keep-free-heartbeat STATE_PATH=/你的持久目录/state-nonidle.json go run ./cmd/keepalive`；这会产生真实 CPU 负载，使用 Ctrl+C 停止。
