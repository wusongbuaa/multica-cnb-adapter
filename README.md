# multica-cnb-adapter

让 Multica 把 [CNB](https://cnb.cool) 仓库当成一台自建 GitLab 来用：
PR 卡片、issue 关联、checks bar、PR 合并推进 issue 状态，这些 Multica 对 GitLab 的原生能力在 CNB 上同样可用。
Multica 不需要任何改动。

适配器只做两件事：

1. 轮询 CNB OpenAPI，把 PR 和 CI 状态的变化翻译成 GitLab 的 `Merge Request Hook` / `Pipeline Hook`，投递给 Multica 的 webhook；
2. 应答 Multica 对 "GitLab" 发起的少量 API 调用（`/api/v4/user`、查 PR 增删行数的 `/api/graphql` 等）。

它不连 Multica 的数据库，落库、关联和状态推进都由 Multica 自己完成。

## 能做什么

和 Multica 的 GitLab 连接能力对齐，不多也不少：

| Multica 功能 | 是否支持 |
|---|---|
| PR 卡片（标题、作者、头像、分支、状态、草稿） | 支持 |
| issue 关联（标题、分支名中的 issue 编号，标题或描述里的 `Closes WS-1` 等关闭关键字） | 支持 |
| checks bar（CI 总体状态） | 支持 |
| PR 合并后自动推进 issue 状态 | 支持：关联的 PR 全部合并后，按工作区的 `pr_merge_status` 推进（默认 Done） |
| issue wakeup `--until-pr merged` | 支持 |
| issue wakeup `--until-pr checks` | 支持，等的是新的 CI 结果，见[兼容性](#与-multica-018-的兼容性) |
| issue wakeup `--until-pr conflicts` | 不支持：Multica 只对 GitHub PR 检测冲突 |
| PR 增删行数（`+x −y`） | 支持，需要 Multica ≥ 0.14.3 |
| 合并时间（`merged_at`）、失败的 check 名称 | 不显示：Multica 的 GitLab 解析不读这些字段 |

## 安装

需要 linux 或 macOS（amd64 / arm64）。

无论用哪种方式运行，适配器只用一个目录：`~/.multica-cnb-adapter`（可用环境变量 `ADAPTER_HOME` 改到别处）。

```
~/.multica-cnb-adapter/
  env          配置（0600，含密钥）
  state.json   已投递的状态，删掉它下一轮按第一次轮询处理
```

### Docker

把宿主机上的 `~/.multica-cnb-adapter` 挂到容器的 `/multica-cnb-adapter`（镜像里的 `ADAPTER_HOME`），容器以目录所有者的身份运行，所以文件归属和权限都和直接安装时一样：

```bash
IMAGE=ghcr.io/wusongbuaa/multica-cnb-adapter:latest
mkdir -m 700 -p ~/.multica-cnb-adapter
docker run --rm --user "$(id -u):$(id -g)" -v ~/.multica-cnb-adapter:/multica-cnb-adapter $IMAGE init
# 编辑 ~/.multica-cnb-adapter/env 填好必填项
docker run --rm --user "$(id -u):$(id -g)" -v ~/.multica-cnb-adapter:/multica-cnb-adapter $IMAGE check
docker run -d --name multica-cnb-adapter --restart unless-stopped \
  --user "$(id -u):$(id -g)" \
  -v ~/.multica-cnb-adapter:/multica-cnb-adapter \
  -p 127.0.0.1:8080:8080 \
  $IMAGE
```

或者用 [`deploy/docker-compose.yml`](deploy/docker-compose.yml)。改了 `env` 之后 `docker restart multica-cnb-adapter` 生效。

镜像基于 distroless，默认以非 root 用户（uid 65532）运行，自带 `HEALTHCHECK`。也可以不挂宿主机目录：用具名卷 `-v multica-cnb-adapter:/multica-cnb-adapter` 保存状态，配置用 `--env-file` 或 `-e` 传入。

### 二进制

单个静态二进制，没有运行时依赖。从 [Releases](https://github.com/wusongbuaa/multica-cnb-adapter/releases) 下载，或者：

```bash
OS=$(uname -s | tr '[:upper:]' '[:lower:]')                       # linux / darwin
ARCH=$(uname -m); case $ARCH in x86_64) ARCH=amd64;; aarch64) ARCH=arm64;; esac
FILE=multica-cnb-adapter_${OS}_${ARCH}.tar.gz
BASE=https://github.com/wusongbuaa/multica-cnb-adapter/releases/latest/download   # 指定版本：.../releases/download/v0.1.0
curl -fsSLO "$BASE/$FILE" && curl -fsSLO "$BASE/checksums.txt"
grep " $FILE\$" checksums.txt | shasum -a 256 -c                  # 校验
tar -xzf "$FILE" multica-cnb-adapter && sudo install -m 755 multica-cnb-adapter /usr/local/bin/

multica-cnb-adapter init      # 生成 ~/.multica-cnb-adapter/env，填好必填项
multica-cnb-adapter check     # 检查 CNB 和 Multica 两侧的凭据
multica-cnb-adapter serve
```

也可以 `go install github.com/wusongbuaa/multica-cnb-adapter/cmd/multica-cnb-adapter@latest`（版本号会显示为 `dev`）。

## 配置

全部配置都是 `ADAPTER_*` 环境变量。适配器启动时读取 `~/.multica-cnb-adapter/env`（不存在则跳过），也可以用 `--env-file FILE` 指定别的文件；进程环境变量优先于文件。
`multica-cnb-adapter init --print` 输出带注释的完整模板（即 [`internal/config/env.example`](internal/config/env.example)），同一个文件也能直接给 `docker run --env-file` 用。

| 变量 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `ADAPTER_MULTICA_WEBHOOK_URL` | 是 | | Multica 连接的 webhook URL（敏感，含连接 id） |
| `ADAPTER_MULTICA_WEBHOOK_SECRET` | 是 | | 该 webhook 的 secret（敏感） |
| `ADAPTER_CNB_TOKEN` | 是 | | CNB 访问令牌，至少 `repo-pr:r`（敏感） |
| `ADAPTER_MULTICA_WORKSPACE_ID` | 是* | | Multica 工作区 id，轮询哪些仓库以它的仓库列表为准 |
| `ADAPTER_MULTICA_TOKEN` | 是* | | Multica 的个人访问令牌（`mul_...`，敏感），用来读仓库列表，见[仓库列表](#仓库列表) |
| `ADAPTER_CNB_REPOS` | 是* | | 固定的仓库列表，逗号分隔，如 `my-org/my-repo`。设置后优先，不再读 Multica |
| `ADAPTER_MULTICA_API_URL` | | webhook URL 中 `/api/webhooks/` 之前的部分 | Multica API 地址，和 webhook 不在同一处时才需要设 |
| `ADAPTER_POLL_INTERVAL` | | `3m` | 轮询间隔，秒数或 `90s`、`5m` 这类写法，最小 10s。启动后先跑一轮，之后按间隔跑 |
| `ADAPTER_POLL_PAGE_SIZE` | | `50` | 每个仓库每轮读取最近更新的 PR 数（1–100） |
| `ADAPTER_CHECKS_WATCH_TIMEOUT` | | `6h` | 未完成 CI 的最长跟踪时间，见下文；`0` 关闭 |
| `ADAPTER_LISTEN_ADDR` | | `:8080` | HTTP 监听地址 |
| `ADAPTER_GITLAB_USERNAME` | | `multica-cnb-adapter` | Multica 里显示的连接账号名 |
| `ADAPTER_GITLAB_TOKEN` | | | 设置后 Multica 必须用它作为连接 token；为空则接受任意 token |
| `ADAPTER_ADMIN_TOKEN` | | | 设置后启用 `POST /admin/poll` |
| `ADAPTER_CNB_API_URL` / `ADAPTER_CNB_WEB_URL` | | `https://api.cnb.cool` / `https://cnb.cool` | 私有化部署的 CNB 地址 |
| `ADAPTER_LOG_LEVEL` / `ADAPTER_LOG_FORMAT` | | `info` / `text` | 日志级别；`text` 或 `json`，输出到 stderr |
| `ADAPTER_HOME` | | `~/.multica-cnb-adapter`（镜像内为 `/multica-cnb-adapter`） | 配置和状态所在目录。只能用环境变量设置，不能写进 env 文件 |

\* `ADAPTER_MULTICA_WORKSPACE_ID` + `ADAPTER_MULTICA_TOKEN`，或者 `ADAPTER_CNB_REPOS`，二选一。

配置有误时进程拒绝启动，并一次性列出所有问题。env 文件权限比 0600 宽时会在日志里警告。

### 仓库列表

适配器每轮轮询前读一次 Multica 工作区的仓库列表（Settings → Code），只取 CNB 上的仓库。在 Multica 里加减仓库，下一轮就生效，不用改配置、不用重启。

- 令牌在 Multica 的 Settings → API tokens 创建，创建者要是该工作区的成员（访客看不到仓库列表）。Multica 没有只读仓库列表的令牌类型：它能做创建者能做的任何事，请按密码保管。
- 令牌快到期时适配器会自动续期，和 Multica 自己的 daemon 一样；适配器停得太久、令牌已经过期时需要重新创建。
- 读取失败，或者列表里一个 CNB 仓库都没有时，沿用上一次的列表（重启后也是），并在日志和 `/healthz` 里报错。
- CNB 令牌读不了的仓库会报错并跳过，不影响其他仓库。

## 接入步骤

1. **CNB**：创建访问令牌，权限至少 `repo-pr:r`（读 PR、变更文件、commit statuses 和用户头像）。适配器对 CNB 只读。
2. **启动适配器**，监听一个 Multica 后端能访问、公网访问不到的地址。
3. **Multica**：Settings → Code → 添加自建 GitLab 连接。实例 URL 填适配器地址（例如 `http://<内网地址>:8080`），token 填 `ADAPTER_GITLAB_TOKEN` 的值（没设置就随便填）。
4. 把 Multica 生成的 webhook URL 和 secret 填进 `ADAPTER_MULTICA_WEBHOOK_URL` / `ADAPTER_MULTICA_WEBHOOK_SECRET`，再填好工作区 id 和 Multica 令牌，重启适配器。
5. 运行检查：

   ```bash
   multica-cnb-adapter check
   ```

   它会读取 Multica 的仓库列表和每个仓库的一个 PR，并向 Multica 发一个 Multica 会忽略的测试事件：401 表示 secret 不对，404 表示 webhook URL 里的连接 id 不对。

不要随手删掉再重建 Multica 里的这条连接：webhook URL 里带着连接 id，重建后旧 URL 立即失效。

## 运行方式

- **历史 PR 静默**：第一次轮询某个仓库时，未合并的 PR 正常投递；在那之前就已合并或关闭的只记录、不投递，避免旧 PR 批量推进 issue 状态。需要回填时用 `/admin/poll?force=1`，先加 `dry_run=1` 看影响面。
- **只在变化时投递**：PR 的 `updated_at`、状态、是否合并、是否草稿、标题、head sha 任一变化才发 MR 事件，所以 `updated_at` 没动但状态变了（打开到合并）也会发；CI 按 (head sha, 总体状态) 去重。没有变化的一轮什么都不发。
- **投递失败自动重试**：Multica 拒收（非 2xx）或网络错误时不记录状态，下一轮重发。重发是幂等的：Multica 按 `updated_at` 判断新旧，同一条事件再入库一次不会把 issue 再推进一遍。
- **未完成的 CI 跟到出结果**：CI 还在跑时 PR 就被合并、关闭或挤出列表页，适配器仍会继续读它的 CI，直到出结果或超过 `ADAPTER_CHECKS_WATCH_TIMEOUT`（从该 head 第一次看到未完成状态起算）。这个值要比最慢的流水线长。
- **增删行数**：每次投递 MR 事件前，先读一次该 PR 的变更文件（CNB `/pulls/{number}/files`），把行数留在内存里。Multica 处理这条事件时会回调 `/api/graphql` 查行数，适配器直接用这份数据回答。读取失败不影响投递，Multica 那边只是不显示（同一个 head 已有的行数会保留）。Multica 只在连接配置了 token 时才回调，没设 `ADAPTER_GITLAB_TOKEN` 时连接 token 随便填一个即可。
- **限流**：CNB 返回 429 时立即结束本轮，下一轮继续。

## 与 Multica 0.18 的兼容性

对照官方 Multica v0.18.0（commit `6fa2e2ea`）的 GitLab Provider、webhook 处理、VCS 入库 SQL 和唤醒条件逐项核对，没有发现不兼容：配置、仓库列表发现和投递行为都不需要改。GitLab 解析器和入库 SQL 在 v0.13.0 到 v0.18.0 之间只变过两处，v0.14.3 加了行数查询，v0.17.1 改了时间戳相同时的入库规则，下文都写了；webhook 处理和唤醒只核对了 v0.18.0，更早的版本没有核对。

### Multica 从 hook 里读什么

| Hook | Multica 读取 | 适配器怎么填 |
|---|---|---|
| `Merge Request Hook` | `X-Gitlab-Token`，与连接的 secret 比较，这就是全部鉴权；`project.path_with_namespace`、`user`；`object_attributes` 的 `iid` `title` `description` `state` `action` `source_branch` `url` `draft` `work_in_progress` `created_at` `updated_at` `last_commit.id` | 由 CNB PR 翻译。`last_commit.id` 是 PR 的 head sha，`updated_at` 是 CNB 自己的 `updated_at`（没有则 `last_acted_at`），不另生成。`merged_at`、`closed_at`、`changes` 等照 GitLab 的样子发，但 Multica 不读 |
| `Pipeline Hook` | `object_attributes` 的 `sha` `status` `url` `finished_at`（空则 `created_at`）；每个 commit 归入固定的 context `gitlab/pipeline`，一条状态 | `sha` 用 PR 的 head sha，不用 CNB commit-statuses 返回的合并结果提交，否则和 PR 对不上；`status` 是 CI 总体状态；`finished_at` 是 PR 的 `updated_at`（没有则 `last_acted_at`） |
| 其他 `X-Gitlab-Event` | 不处理，照样回 202 | `multica-cnb-adapter check` 发的 `System Hook` 落在这里 |

状态只看 `state`，Multica 把它归成 `merged`、`closed`、`draft`、`open`；`action` 读了但不据此判定。CI 状态归成 `passed`（`success`、`skipped`）、`failed`（`failed`、`canceled`），其余都算还在跑。

### 入库规则

- **MR 事件**：Multica 拿 `updated_at` 和库里这条 PR 的记录比新旧。
  - v0.17.1 起（含 0.18.0），按时间戳分三种，“已合并改回未合并”只在时间戳相等时被拒：
    - **更晚**：覆盖，内容不限，把已合并的 PR 改回未合并也会入库。
    - **相等**：也覆盖，打开到合并、改标题都生效；唯独不把已合并的 PR 改回未合并。
    - 更旧：丢弃。
  - v0.17.0 及更早：相等或更新的都覆盖，包括把已合并改回未合并；更旧的丢弃。
- **CI 事件**：每个 commit 一条，时间戳不比库里的旧就覆盖，没有时间戳的按到达时间入库。CI 在 PR 的 `updated_at` 没动时从运行中变为成功，后一条照样生效。
- **合并推进**：Multica 在两种情况下重新判定 issue 状态：PR 与 issue 的关联变了（新关联上，或未合并的 PR 不再声明这个编号），或者这个 PR 刚变成已合并。判定规则是关联的 PR 全部已合并才推进，所以同一次合并的事件重发多少次都只推进一遍；两个 PR 关联同一个 issue 时，后合并的那个才推进。
- **丢弃不通知**：被丢弃的事件 Multica 也回 202。适配器日志里的 `delivered` 只说明 Multica 收下了，不说明它采纳了。

### 唤醒

`multica issue wakeup create --until-pr checks|merged|conflicts` 是 CLI 的写法，存进规则的是协议条件 `pull_request` 的 `checks_finished`、`merged`、`conflicts`，在 Multica 的界面和 API 里看到的是后者。Multica 至多每 30 秒检查一次，关联 PR 有新事件时也会提前检查。

| 能力 | 支持 | 说明 |
|---|---|---|
| PR 关联 | 是 | 标题、分支名里的 issue 编号直接关联；描述里只有跟在 `Closes` / `Fixes` / `Resolves` 后面的编号才关联，只写编号不关联。关键字只负责关联 |
| 合并推进 issue 状态 | 是 | 关联的 PR 全部合并后，issue 移到工作区 `pr_merge_status` 指定的状态，默认 Done，设为 `none` 则不动；单个 issue 上也能关掉。issue 已完成、已取消，或目标状态不在项目工作流里时不动 |
| `--until-pr merged` | 是 | 任何一个关联的 PR 已合并就满足；注册时已经满足，下一次检查就触发 |
| `--until-pr checks` | 是 | 按关联 PR **当前 head** 的 CI 状态判定：有失败就触发，全部通过也触发，还在跑或没有状态就继续等。它等的是新的结果：注册时已经出结果的 head 不算，要等新 head，或同一 head 重跑出不同结果；同一 head 重跑、结果相同的，不一定会再触发，见[已知限制](#已知限制) |
| `--until-pr conflicts` | 否 | Multica 只对 GitHub PR 检测冲突。CNB 上的 PR 永远不满足，规则一直挂着，`last_error` 是 `Condition pending: Merge conflicts can only be detected on GitHub pull requests; …` |

### 重复与乱序

- 重复轮询：适配器只在上面列的签名变化时发 MR 事件，没变化的一轮什么都不发，重启后也一样。
- 重发：投递失败的那条下一轮重发，Multica 按 `updated_at` 幂等处理。
- 乱序：每个 PR 的事件按顺序投递。某条没发出去时状态不前进，下一轮重新读 CNB、发当时最新的样子，不会把旧快照补发到新快照后面。真有旧事件到了 Multica，它也按 `updated_at` 丢弃。

### 已知限制

- CI 跑得比 `ADAPTER_CHECKS_WATCH_TIMEOUT` 还久，并且 PR 已经合并、关闭或者被挤出列表页：适配器停止跟踪，最终结果不再投递，Multica 的 checks bar 停在最后投递的状态，`--until-pr checks` 也就一直等。超时只管这类需要额外跟踪的 PR。留在列表页上的未合并 PR，CI 每轮都读，跑多久都跟到出结果。有这类长流水线时，把这个值调到比它长。
- 同一个 head 重跑，结果不变（成功到成功）：`--until-pr checks` 会不会再触发，取决于中间状态有没有被看到。重跑出不同结果（比如失败）的不受影响，照常触发。
  - 重跑在两轮轮询之间开始并结束：适配器按 (head, 结果) 去重，不投递，Multica 里没有新东西，不触发。
  - 适配器赶上了重跑，投递 pending 再投递 success，Multica 也在 pending 期间评估过条件：那时条件不满足，规则不再记得上次满足过，随后的成功算新的，再触发一次。
  - 适配器投递了 pending 和 success，但 Multica 没在 pending 期间评估：它前后看到的是同一个结果，不触发。
- PR 被挤出列表页之后，适配器改用 get-pull 读它，这个接口不带时间戳，这时发的 Pipeline Hook 也没有，Multica 就按到达时间入库。之后同一 head 再来一条带真实时间戳的 Pipeline Hook（PR 回到列表页），只要它的 `updated_at` 比那次到达早，这条就被丢弃，仍回 202，库里停在先前入库的状态，比如最终结果没更新。这不需要两边的时钟有偏差：PR 没有新改动却回到列表页时，它的 `updated_at` 本来就早于那次到达。PR 又有改动、`updated_at` 比那次到达晚的，照常入库。这是模拟服务上的结果，真实 CNB 上会不会遇到见[测试边界](#测试边界)。
- 适配器照实投递 CNB 报告的状态，不拦“已合并又变回未合并”。v0.17.1 起 Multica 按 `updated_at` 区分：时间戳没变的（先 `merged(T)`，再 `open(T)`）收下但不采纳，库里仍是 merged；时间戳更晚的（`open(T+1h)`）采纳，库里变成 open。v0.17.0 及更早两种都采纳。三条投递都回 202。这是 Multica 服务端的入库规则，不代表 CNB 实际会先后发出这样的事件。

### 测试边界

- 适配器一侧的测试都在本地跑，CNB 和 Multica 都是模拟服务，不连任何真实实例。
- GitLab 解析这部分和 Multica v0.18.0 的真实代码对过：`internal/testdata/multica-v0.18.0/normalized.json` 是那段代码读适配器 payload 的结果，重跑方法见同目录的 README。
- 入库规则、关联和唤醒是按 Multica v0.18.0 源码转写的测试替身（`internal/server/multica_v0180_test.go`），真实的 poller 和两个客户端对着它跑。没有对着真实运行的 Multica 和数据库验证，GitHub PR、合并后 issue 状态的实际流转也不在其中。
- [已知限制](#已知限制)里的合并回退、缺时间戳和同一 head 重跑是模拟推演：把 v0.18.0 的入库 SQL（`vcs.sql` 的 `UpsertVCSPullRequest`、`UpsertVCSCommitStatus`）和条件评估（`issue_wakeup_condition.go` 的 `pollCondition`）转写进测试替身，再按指定的顺序投递事件。合并回退依次发 `merged(T)`、`open(T)`、`open(T+1h)`；缺时间戳用同一个时钟，先发不带时间戳的 pending，再发同一 head、时间戳早一分钟的 success；重跑分“两轮之间跑完”“适配器投递了中间状态且 Multica 在 pending 期间评估过”“适配器投递了中间状态但 Multica 错过了 pending”三种。它们说明 Multica 收到这样一串事件会怎么入库、会不会触发，不代表 CNB 实际会生成这些事件序列。缺时间戳那条在真实 CNB 上的前提（PR 没有新改动却回到列表页，并且恰好在这一轮出 CI 结果）没有验证。
- `multica chat wakeup create --until-pr owner/repo#N` 的参数说明写的是 GitHub，没有验证它对 CNB 的 PR 是否有效。

## HTTP 接口

| 路径 | 说明 |
|---|---|
| `GET /healthz` | 版本、仓库数和来源（`repo_source`）、轮询间隔和上一轮统计（`errors` 为空即正常）；不含任何密钥 |
| `POST /admin/poll` | 立即跑一轮。参数 `force=1`（忽略已记录状态，把列表页上的 PR 全部重发，包括已合并的）、`dry_run=1`（只统计不投递、不写状态）。需要 `Authorization: Bearer $ADAPTER_ADMIN_TOKEN` |
| `GET /api/v4/user`、`/api/v4/version`、`/api/v4/projects/{path}` | 给 Multica 调用的 GitLab 兼容接口；`projects` 只对正在轮询的仓库返回 200 |
| `POST /api/graphql` | 只回答 Multica 查 MR `diffStatsSummary`（增删行数、文件数）的查询，其他查询返回 GraphQL 错误 |

```bash
curl -s localhost:8080/healthz
curl -s -X POST -H "Authorization: Bearer $ADAPTER_ADMIN_TOKEN" 'localhost:8080/admin/poll?force=1&dry_run=1'
```

## 排查

| 现象 | 原因 |
|---|---|
| 日志里 CNB 401/403 | `ADAPTER_CNB_TOKEN` 错误、过期或权限不足 |
| 投递 401 | `ADAPTER_MULTICA_WEBHOOK_SECRET` 与 Multica 不一致 |
| 投递 404 | webhook URL 里的连接 id 不对（连接被重建过？） |
| 日志有 `delivered merge request`，Multica 上没变化 | Multica 丢弃了这条事件，但仍回 202：它的 `updated_at` 比 Multica 里记录的旧（CNB 上的 `updated_at` 回退了）；或者 v0.17.1 起 `updated_at` 没变，而它想把已合并的 PR 改回未合并，这是 Multica 的规则，不是故障。`updated_at` 更晚的回退会被采纳（入库状态变成 open），不属于这一行 |
| 日志有 `delivered pipeline`，checks bar 没变化 | 多数不是故障：CI 从 pending 变 running，Multica 都算“进行中”；或者 PR 刚推了新提交而这一轮 MR 事件没发出去（日志的 `errors` 里有），Multica 里的 PR 还指着旧 head，下一轮重发后恢复 |
| 启动报 `cannot load state` | `~/.multica-cnb-adapter/state.json` 损坏；移走它即可，下一轮按第一次轮询处理 |
| 报 `repository list: ... HTTP 401` | `ADAPTER_MULTICA_TOKEN` 过期或被吊销，重新创建一个 |
| PR 没出现在 issue 上 | 仓库不在 Multica 的仓库列表里，或者标题、分支名里没有 issue 编号，描述里也没有关闭关键字 |
| `--until-pr merged` 不触发 | issue 没有关联的 PR（规则的 `last_error` 含 `No pull request is linked to this issue`），或者合并事件还没投递：看适配器日志和 `/healthz` 里 `last_poll` 的 `errors` |
| `--until-pr checks` 一直等 | ① issue 没有关联的 PR；② CI 还在跑；③ PR 已合并、关闭或被挤出列表页，CI 又跑了超过 `ADAPTER_CHECKS_WATCH_TIMEOUT`，适配器已停止跟踪，调大它；④ 注册时 CI 已经出结果，这个条件等的是新的结果，再推一次提交，或等重跑出不同结果。同一 head 重跑、结果相同的不一定再触发，见[已知限制](#已知限制) |
| `--until-pr conflicts` 一直等 | 预期行为：Multica 只对 GitHub PR 检测冲突，CNB 的 PR 上用不了 |

## 开发

```bash
make lint test      # gofmt、go mod tidy、go vet、go test -race
make build          # 本机二进制
make snapshot       # 用 GoReleaser 构建全部产物（压缩包、镜像），不发布
```

`internal/testdata` 里是脱敏后的 CNB 接口响应和对应的 GitLab payload 期望输出，`internal/gitlab` 的测试逐项比对，协议翻译的任何改动都会体现在这里。

`internal/testdata/multica-v0.18.0` 是和 Multica 对照用的：`normalized.json` 记录 Multica v0.18.0 自己的 GitLab 解析器把这些 payload 读成什么，生成它的测试要放进 Multica 的源码树里跑，方法见同目录的 README。协议翻译改了，就重新生成一遍并跑 `go test ./internal/server`。

发布：推送 `v*` tag，GitHub Actions 用 GoReleaser 构建并发布 Release（各平台压缩包和 `checksums.txt`）和 `ghcr.io` 多架构镜像。带 `-` 的版本（如 `v0.2.0-rc.1`）标为预发布，不更新镜像的 `latest` 标签，也不算 `releases/latest`。

## 许可

[MIT](LICENSE)
