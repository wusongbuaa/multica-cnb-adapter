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
| issue 关联（标题、分支名中的 issue key，描述里的 `Closes WS-1` 等关闭关键字） | 支持 |
| checks bar（CI 总体状态） | 支持 |
| PR 合并后自动推进 issue 状态 | 支持 |
| issue wakeup `--until-pr merged` / `checks_finished` | 支持 |
| PR 增删行数（`+x −y`） | 支持，需要 Multica ≥ 0.14.3 |
| `merged_at`、wakeup `conflicts` 条件、失败 check 名称 | 不支持（Multica 的 GitLab 解析不读这些字段） |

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
| `ADAPTER_POLL_INTERVAL` | | `3m` | 轮询间隔，秒数或 `90s`、`5m` 这类写法，最小 10s |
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
- **只在变化时投递**：PR 的 `updated_at`、状态、是否合并、是否草稿、标题、head sha 任一变化才发 MR 事件；CI 按 (head sha, 总体状态) 去重。
- **投递失败自动重试**：Multica 拒收（非 2xx）或网络错误时不记录状态，下一轮重发。Multica 按 `updated_at` 去重，重发无害。
- **未完成的 CI 跟到出结果**：CI 还在跑时 PR 就被合并、关闭或挤出列表页，适配器仍会继续读它的 CI，直到出结果或超过 `ADAPTER_CHECKS_WATCH_TIMEOUT`（从该 head 第一次看到未完成状态起算）。这个值要比最慢的流水线长。
- **增删行数**：每次投递 MR 事件前，先读一次该 PR 的变更文件（CNB `/pulls/{number}/files`），把行数留在内存里。Multica 处理这条事件时会回调 `/api/graphql` 查行数，适配器直接用这份数据回答。读取失败不影响投递，Multica 那边只是不显示（同一个 head 已有的行数会保留）。Multica 只在连接配置了 token 时才回调，没设 `ADAPTER_GITLAB_TOKEN` 时连接 token 随便填一个即可。
- **限流**：CNB 返回 429 时立即结束本轮，下一轮继续。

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
| 投递成功但 Multica 没变化 | PR 的 `updated_at` 没比 Multica 里记录的新，Multica 会静默丢弃 |
| 启动报 `cannot load state` | `~/.multica-cnb-adapter/state.json` 损坏；移走它即可，下一轮按第一次轮询处理 |
| 报 `repository list: ... HTTP 401` | `ADAPTER_MULTICA_TOKEN` 过期或被吊销，重新创建一个 |
| PR 没出现在 issue 上 | 仓库不在 Multica 的仓库列表里，或者标题、分支名、描述里没有 issue 编号 |

## 开发

```bash
make lint test      # gofmt、go mod tidy、go vet、go test -race
make build          # 本机二进制
make snapshot       # 用 GoReleaser 构建全部产物（压缩包、镜像），不发布
```

`internal/testdata` 里是脱敏后的 CNB 接口响应和对应的 GitLab payload 期望输出，`internal/gitlab` 的测试逐项比对，协议翻译的任何改动都会体现在这里。

发布：推送 `v*` tag，GitHub Actions 用 GoReleaser 构建并发布 Release（各平台压缩包和 `checksums.txt`）和 `ghcr.io` 多架构镜像。带 `-` 的版本（如 `v0.2.0-rc.1`）标为预发布，不更新镜像的 `latest` 标签，也不算 `releases/latest`。

## 许可

[MIT](LICENSE)
