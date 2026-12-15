# lark_forsaken_mail

把发往自有域名的邮件转发到飞书或 Lark。

服务监听 SMTP `25` 端口，根据邮件信封中的 `RCPT TO` 找到域名所属用户，再把正文、附件和常用操作发送成机器人消息。用户可以在飞书中绑定域名、管理屏蔽名单和切换语言，无需单独的管理后台。

一次部署可以同时承载多个飞书 / Lark 应用（下称 **App**）。每个 App 有自己的 Lark 凭据、用户空间、域名归属、管理员与上传配置，共用同一个 SMTP 入口和同一个 SQLite 数据库。

```text
互联网邮件 -> MX -> lark_forsaken_mail:25 -> App default    -> 飞书私聊
                         |                -> App lark-global -> Lark 私聊
                         |
                         +-> SQLite（域名、屏蔽名单、用户设置，均带 app_id）
```

## 目录

- [功能](#功能)
- [部署前准备](#部署前准备)（含版本要求）
- [1. 创建机器人应用](#1-创建机器人应用)
- [2. 配置 DNS](#2-配置-dns)
- [3. 创建配置文件](#3-创建配置文件)
- [4. 启动容器](#4-启动容器)
- [5. 开始收信](#5-开始收信)
- [配置参考](#配置参考)
- [安全说明](#安全说明)
- [升级流程](#升级流程)
- [HTML 邮件在线查看（可选）](#html-邮件在线查看可选)
- [常见问题](#常见问题)
- [开发](#开发)

## 功能

- 按收件域名把邮件路由给对应 App 的飞书 / Lark 用户
- 一份配置声明多个 App，可同时混合 `feishu` 与 `lark` 两种平台
- 支持纯文本、HTML 正文和附件
- 通过卡片绑定、查看和解绑域名
- 屏蔽发件人、发件域名或收件地址
- 中英文界面
- 按 App 隔离的管理员广播
- SQLite 持久化，无需外部数据库
- 每个 App 一条 WebSocket 长连接接收机器人事件，无需公网 Webhook
- 可选接入 Cloudflare Worker，在浏览器中查看 HTML 邮件

> 这是一个入站 SMTP 服务，没有 SMTP AUTH，也不提供外发中继。只有已被绑定的域名才收信，其余收件地址在 `RCPT TO` 阶段即被拒绝。请只将需要接收邮件的域名 MX 指向它，并按需调整邮件大小、收件人数、连接数和超时限制，详见「[安全说明](#安全说明)」。

## 部署前准备

你需要：

- 一台有公网 IP 的 Linux 服务器，入站 `25/tcp` 可用
- 一个可修改 DNS 记录的域名
- 每个 App 一个飞书或 Lark 企业自建应用
- Docker

部分云厂商默认封禁 `25` 端口。部署前先确认安全组、防火墙和云平台策略都允许入站 SMTP。

### 版本要求

| 组件 | 版本 | 用途 |
| --- | --- | --- |
| Docker | 20.10 或更高 | 运行镜像（推荐的部署方式） |
| Go | 1.26 或更高，推荐 `1.27.5` | 仅从源码构建或运行测试时需要；CI 与镜像都用 `1.27.5` 构建 |
| Node.js | 20 或更高 | 仅运行 Cloudflare Worker 的测试时需要 |

镜像基于 `alpine:3.25`，提供 `linux/amd64` 与 `linux/arm64` 两种架构，进程以非 root 用户运行（见「[安全说明](#安全说明)」）。

## 1. 创建机器人应用

飞书使用 [飞书开放平台](https://open.feishu.cn/)，国际版 Lark 使用 [Lark Developer](https://open.larksuite.com/)。**每个 App 都要在它自己的平台上单独创建应用**，下面的步骤需要按 App 重复执行一次。

1. 创建企业自建应用，开启机器人能力。
2. 记录 App ID 和 App Secret。
3. 在“事件与回调”中选择**长连接**。
4. 添加下面三个事件：

   | 事件 | 用途 |
   | --- | --- |
   | `im.message.receive_v1` | 接收用户私聊消息 |
   | `card.action.trigger` | 接收卡片按钮和表单操作 |
   | `application.bot.menu_v6` | 接收机器人菜单点击 |

5. 申请下面的应用权限：

   | 权限 | 用途 |
   | --- | --- |
   | `im:message.p2p_msg:readonly` | 读取发给机器人的单聊消息 |
   | `im:message:send_as_bot` | 发送文本、卡片和文件消息 |
   | `im:resource` | 上传邮件附件 |

6. 发布应用版本，并确保目标用户可以使用该应用。

长连接模式不需要公网回调地址。`verification_token` 和 `encrypt_key` 也可以留空。

### 配置机器人菜单

菜单不是必需的，但建议配置。菜单项的 `event_key` 必须与下表完全一致，且每个 App 都要各自配置一遍：

| 菜单名称 | `event_key` |
| --- | --- |
| 快速开始 | `quick_start` |
| 我的域名 | `my_domains` |
| 屏蔽管理 | `block_mgmt` |
| 帮助 | `help` |
| 语言 | `lang` |

### 逐 App 检查清单

新增一个 App，或排查某个 App 不工作时，对**该 App** 逐项核对下面三类条目：

**一、最小权限项**（在该 App 所属平台的“权限管理”中）

- [ ] `im:message.p2p_msg:readonly` 已申请并生效
- [ ] `im:message:send_as_bot` 已申请并生效
- [ ] `im:resource` 已申请并生效（缺少它只会丢附件，正文仍能送达）

**二、事件订阅项**（在“事件与回调”中）

- [ ] 接收方式为**长连接**，不是 Webhook
- [ ] `im.message.receive_v1` 已订阅
- [ ] `card.action.trigger` 已订阅
- [ ] `application.bot.menu_v6` 已订阅

**三、菜单 `event_key` 项**（在“机器人 → 自定义菜单”中）

- [ ] `quick_start`
- [ ] `my_domains`
- [ ] `block_mgmt`
- [ ] `help`
- [ ] `lang`

**四、收尾项**

- [ ] 应用版本已发布，目标用户在可用范围内
- [ ] `apps` 数组中已有该 App 的元素，`id` 为小写标识，`platform` 与平台一致
- [ ] 该 App 的 `mail_domain` 与 `*.<default_mail_domain>` 的 DNS 记录已生效（见下一节）
- [ ] 已重启进程（不支持运行期热增删 App）

## 2. 配置 DNS

DNS 是**按 App** 配置的：每个 App 有自己的 `mail_domain`，该 App 的所有 MX 记录都指向它自己的 `mail_domain`。下面假设两个 App：

| App_ID | `platform` | `mail_domain` | `default_mail_domain` |
| --- | --- | --- | --- |
| `default` | `feishu` | `mx.example.com` | `inbox.example.com` |
| `lark-global` | `lark` | `mx-intl.example.com` | `inbox-intl.example.com` |

服务器公网 IP 为 `203.0.113.10`。需要的记录：

| 类型 | 主机记录 | 值 | 说明 |
| --- | --- | --- | --- |
| `A` | `mx` | `203.0.113.10` | App `default` 的邮件服务器地址 |
| `A` | `mx-intl` | `203.0.113.10` | App `lark-global` 的邮件服务器地址 |
| `MX` | `*.inbox` | `mx.example.com`，优先级 `10` | App `default` 的自动分配域名 |
| `MX` | `*.inbox-intl` | `mx-intl.example.com`，优先级 `10` | App `lark-global` 的自动分配域名 |

**多个 App 的 `mail_domain` 可以指向同一台服务器地址**（本例中 `mx` 与 `mx-intl` 都是 `203.0.113.10`），也可以直接让多个 App 共用同一个 `mail_domain`。服务只有一个 SMTP 端口，邮件归属完全由收件域名决定，与 MX 目标主机名无关。

### 模型一：自定义域的 MX 指向该 App 的 `mail_domain`

用户在某个 App 中绑定自有域名时，该域名的 MX 必须指向**这个 App** 的 `mail_domain`：

```dns
user-domain.com.       MX  10  mx.example.com.        ; 绑定在 App default
intl-customer.com.     MX  10  mx-intl.example.com.   ; 绑定在 App lark-global
```

自检命令：

```bash
dig +short MX user-domain.com
# 期望出现 App default 的 mail_domain：10 mx.example.com.

dig +short MX intl-customer.com
# 期望出现 App lark-global 的 mail_domain：10 mx-intl.example.com.
```

### 模型二：`*.<default_mail_domain>` 的 wildcard MX 指向该 App 的 `mail_domain`

“快速开始”生成的随机域名形如 `<随机名>.<default_mail_domain>`，例如 `quiet-river.inbox.example.com`。所以每个 App 的 `default_mail_domain` 需要一条 wildcard MX：

```dns
*.inbox.example.com.       MX  10  mx.example.com.        ; App default
*.inbox-intl.example.com.  MX  10  mx-intl.example.com.   ; App lark-global
```

自检命令（任取一个子域名探测即可，wildcard 对所有子域名生效）：

```bash
dig +short MX probe.inbox.example.com
# 期望出现 App default 的 mail_domain：10 mx.example.com.

dig +short MX probe.inbox-intl.example.com
# 期望出现 App lark-global 的 mail_domain：10 mx-intl.example.com.
```

MX 的目标必须能通过 `A` 或 `AAAA` 解析到服务器：

```bash
dig +short A mx.example.com
# 期望：203.0.113.10
dig +short A mx-intl.example.com
# 期望：203.0.113.10
```

使用 Cloudflare DNS 时，`mx.example.com` 与 `mx-intl.example.com` 都要设为“仅 DNS”，不能开启代理。

### SMTP 问候主机名的取值规则

SMTP 问候（EHLO）主机名是**进程级**的，只有一个，取值规则分两级：

1. 顶层（`apps` 之外）的 `mail_domain` 非空时，用它作为问候主机名。它只用于问候，不参与任何 App 的域名分配与 MX 指向提示。
2. 顶层未提供 `mail_domain` 时，取 **App_ID 字节序最小**的那个 App 的 `mail_domain`。上例中即 `default` 的 `mx.example.com`（`default` < `lark-global`）。

启动日志的 `greet=` 与 `greet_source=` 会打印最终取值及其来源（`global` 或 `app=<App_ID>`）。

## 3. 创建配置文件

创建 `config.json`。可以先复制示例，再替换其中的域名和应用凭据：

```bash
cp config-simple.json config.json
```

示例文件包含两个 App 的完整字段和占位凭据；不启用对应功能时，请将可选字段设为空字符串或直接删除。

下面是一份包含两个 App 的可用配置（密钥类字段均为占位值）：

```json
{
  "default_lang": "zh",
  "mailin": {
    "host": "0.0.0.0",
    "port": 25
  },
  "mail_domain": "mx.example.com",
  "apps": [
    {
      "id": "default",
      "name": "Feishu 主应用",
      "platform": "feishu",
      "mail_domain": "mx.example.com",
      "default_mail_domain": "inbox.example.com",
      "app_id": "cli_feishu_app_id_here",
      "app_secret": "feishu_app_secret_here",
      "verification_token": "feishu_verification_token_here",
      "encrypt_key": "feishu_encrypt_key_here",
      "admin_open_id": "ou_feishu_admin_open_id_here",
      "upload_url": "",
      "upload_token": ""
    },
    {
      "id": "lark-global",
      "name": "Lark 国际版",
      "platform": "lark",
      "mail_domain": "mx-intl.example.com",
      "default_mail_domain": "inbox-intl.example.com",
      "app_id": "cli_lark_app_id_here",
      "app_secret": "lark_app_secret_here",
      "verification_token": "lark_verification_token_here",
      "encrypt_key": "lark_encrypt_key_here",
      "admin_open_id": "ou_lark_admin_open_id_here",
      "upload_url": "",
      "upload_token": ""
    }
  ]
}
```

只部署一个 App 时，`apps` 数组里放一个元素即可；元素数量上限为 64。

### 三个容易混淆的字段：逐字段对照

| 字段 | 是否写入数据库 | 作用 |
| --- | --- | --- |
| `apps[].id`（App_ID） | **是** | App 的唯一标识。写入数据库所有用户相关表的 `app_id` 列，是数据关联（域名归属、屏蔽名单、语言偏好、广播任务）与日志标识（日志行的 `app=<App_ID>`）的唯一依据。人工指定，只接受小写：`a-z`、`0-9`、`-`、`_`，长度 1..64。 |
| `apps[].app_id`（Lark_App_ID） | 否 | Lark 开放平台的应用 ID，形如 `cli_...`。**仅用于 Lark 侧的 API 与 WebSocket 鉴权，不进入数据库主键**，因此换发凭据不影响任何既有数据。 |
| `apps[].platform` | 否 | 决定该 App 的开放平台端点：据此确定该 App 的 **API 基址**与 **WebSocket 接入地址**。取值只能是 `feishu` 或 `lark`，区分大小写（`Feishu`、`LARK` 会导致启动失败），且没有默认值。 |

换句话说：`id` 决定“看到哪些数据”，`app_id` 决定“用哪套凭据登录”，`platform` 决定“连哪个开放平台”。三者互相独立，可以各自变更。

- `default_lang` 可选 `zh` 或 `en`，是全局字段。
- 不使用管理员广播时不要填写 `admin_open_id`，该 App 的广播能力随之不可用。
- 不使用 HTML 在线查看时不要填写 `upload_url` 和 `upload_token`，两者必须同时设置。`upload_token` 以 `Authorization: Bearer` 头发送，`upload_url` 请使用 `https://`。

## 4. 启动容器

```bash
mkdir -p data

docker run -d \
  --name lark-forsaken-mail \
  --restart unless-stopped \
  --stop-timeout 40 \
  -p 25:25 \
  -v "$(pwd)/config.json:/app/config.json:ro" \
  -v "$(pwd)/data:/data" \
  ghcr.io/blee0036/lark_forsaken_mail:latest
```

容器内的配置路径是 `/app/config.json`，默认 `CMD` 为 `./bot -config /app/config.json`。新配置格式不改变这两者：仍然把自己的 `config.json` 挂载到 `/app/config.json` 即可，无需覆盖 `CMD`。镜像内置的 `DATA_DIR=/data` 同样不变。

进程以非 root 用户 `app`（UID/GID `10001`）运行。镜像的入口脚本（`ENTRYPOINT`）以 root 启动后先把 `/data` 的属主改为 `10001`，再降权执行 `CMD`。因此：

- 挂载的 `config.json` 必须对 UID `10001` 可读，例如 `chmod 644 config.json`；权限为 `600` 且属主不是 `10001` 时，启动会报 `permission denied`。
- 宿主机上的 `data` 目录在首次启动后归 `10001` 所有，备份、恢复或删除其中的文件时需要 `sudo`。旧版镜像以 root 写下的数据目录会在启动时自动改好属主，无需手工处理。
- 想用其它 UID 运行时加 `--user <uid>:<gid>`，此时入口脚本不做任何改动，需自行保证该用户能写 `data` 目录。

生产环境建议把 `latest` 换成具体版本号。镜像支持 `linux/amd64` 和 `linux/arm64`。

`--stop-timeout 40` 让 `docker stop` 最多等 40 秒再强制结束进程。服务收到停止信号后最多用 30 秒处理完进行中的会话和投递队列中的邮件，而 Docker 默认只等 10 秒。

查看启动日志：

```bash
docker logs -f lark-forsaken-mail
```

启动成功后会看到逐 App 一行的汇总（按 App_ID 升序），以及一行全局汇总：

```text
app ready: app=default app_name="Feishu 主应用" platform=feishu lark_app_id=cli_xxx mail_domain=mx.example.com default_mail_domain=inbox.example.com admin_configured=true upload_configured=false
app ready: app=lark-global app_name="Lark 国际版" platform=lark lark_app_id=cli_yyy mail_domain=mx-intl.example.com default_mail_domain=inbox-intl.example.com admin_configured=true upload_configured=false
startup complete: apps=2 platform_feishu=1 platform_lark=1 smtp=0.0.0.0:25 greet=mx.example.com greet_source=global
```

（实际日志每行前面还有日期和时间。）

日志行都带 `app=<App_ID>`。按 App 取日志时，要把 `app=<App_ID>` 当作一个完整字段来匹配。下例取 `lark-global` 的日志，换成别的 App 只需改掉其中的 App_ID：

```bash
docker logs lark-forsaken-mail 2>&1 | grep -E '(^|[[:space:]])app=lark-global([[:space:]]|$)'
```

这样能取到该 App 的域名绑定、邮件投递与广播日志。使用这条配方时注意：

- **`2>&1` 不能省**：服务日志写在容器的 stderr，不合并的话 `grep` 收不到它们，终端上仍会原样显示全部日志。
- **两侧界定符都不能省**：App_ID 最短 1 个字符，且可以互为前缀（如 `team` 与 `team-a`），`grep 'app=team'` 会连 `team-a` 的行一起取出。`grep -w` 也不行：`-` 不算单词字符，`app=team-a` 里的 `app=team` 照样算一个完整单词。左侧界定符还排除了全局汇总行里的 `greet_source=app=<App_ID>`，那一行不属于任何 App。
- **这是子串近似**：某个字段的取值内含 `app=<App_ID>` 字样时，该行也会被取到。例如 App `default` 的 `name` 写成 `ops app=lark-global x`，它的日志行带 `app=default app_name="ops app=lark-global x"`，上面的命令会把这些行也算给 `lark-global`。一行归属哪个 App，精确判定以按键解析出的 `app` 字段取值为准。
- **只覆盖带 `app=` 键的行**：没有统一到 `app=` 键的输出，这条配方取不到，对它们是不完备的。已知的包括：Lark SDK 自己打印的长连接日志（不带 App 标识）；配置校验失败时的 `fatal: …` 行（App 以 `app "<App_ID>" (apps[N])` 或 `apps[N]` 的形式出现）；首个启动失败的 App 导致进程退出时的 `fatal: start lark manager: lark: app <App_ID> startup failed: …`；致命 WebSocket 错误触发退出时的 `lark websocket fatal error: lark: app <App_ID> fatal websocket error: …`（这一类另有一行带 `app=` 的同义记录）。排查配置错误、启动失败或进程退出时，请直接看完整日志。

`app_secret`、`verification_token`、`encrypt_key`、`upload_token` 的值不会出现在任何日志中。

SQLite 数据库保存在宿主机的 `./data/mail.db`。备份时应同时处理 SQLite 的 `mail.db-wal` 和 `mail.db-shm`，最简单的方式是先停止容器再备份整个 `data` 目录。

### 容器 smoke test

仓库自带两个容器 smoke test 脚本，用来确认镜像在新配置格式下按上文「4. 启动容器」的方式启动即可工作：[`scripts/docker-smoke-test.sh`](scripts/docker-smoke-test.sh) 与它的 PowerShell 版本 [`scripts/docker-smoke-test.ps1`](scripts/docker-smoke-test.ps1)，两者判据相同。先启动 Docker，再在仓库根目录执行其中一个：

```bash
bash scripts/docker-smoke-test.sh
```

```powershell
pwsh -File scripts/docker-smoke-test.ps1
```

PowerShell 版需要 PowerShell 7.2 或更高版本（`pwsh`）。Windows 自带的 Windows PowerShell 5.1 会把 `docker` 写到 stderr 的输出当成终止错误，脚本最迟在读取容器日志时就会中断（服务日志写在 stderr），得不出结论。

脚本的 `docker run` 沿用上文命令的两个挂载，镜像则从仓库根目录本地构建，工作目录换成临时目录：

- 配置就是仓库里的 [`config-simple.json`](config-simple.json)，即含顶层 `apps` 数组的新格式。脚本把它复制为临时目录下的 `config.json`，并从中读出全部 App_ID；`apps` 里没有条目时直接判失败。
- 这份配置只读挂载到 `/app/config.json`，临时的 `data` 目录挂载到 `/data`。`docker run` 不带 `--entrypoint`，镜像名之后也不跟命令，所以**不覆盖** `/app/config.json` 这一路径，也**不覆盖**默认 `CMD`，容器按 `./bot -config /app/config.json` 启动。

`config-simple.json` 里是占位凭据，容器连不上飞书 / Lark，最终会在 WebSocket 建连或凭据校验阶段失败退出。这是预期结果，不算失败。判定通过需要同时满足：

- 没有在建立第一条 WebSocket 之前的阶段（配置加载、数据库打开与迁移、App 注册等）失败；
- 日志里有迁移结果行（`migration committed …` 或 `migration skipped …`）；
- 进程进入了 WebSocket / 凭据校验阶段；
- 挂载的 `data` 目录下生成了 `mail.db`；
- `apps` 里的每个 App_ID 都出现在启动日志中，证明整个数组都被读取，而不只是第一个 App。

通过时退出码为 `0`，否则非 `0`。结束后脚本会删除测试容器和临时目录。默认把宿主机 `25` 端口映射进容器，本机 `25` 端口已被占用（例如正式容器正在运行）时，用环境变量 `SMOKE_HOST_PORT` 换一个端口。其余可调项（镜像 tag、等待时长、跳过构建等）见两个脚本的头注释。脚本没有接入 CI，需要手动运行。

### 从源码运行

需要 Go `1.26` 或更高版本（推荐 `1.27.5`，与 CI 和镜像一致）：

```bash
cp config-simple.json config.json
go run ./cmd/bot -config config.json
```

直接监听 `25` 端口通常需要 root 权限或 `CAP_NET_BIND_SERVICE`。

## 5. 开始收信

在飞书 / Lark 中打开机器人：

1. 点击“快速开始”，获取一个自动分配的域名。
2. 或点击“我的域名”，绑定已经配置好 MX 的自有域名。
3. 向该域名下的任意地址发送邮件，例如 `anything@quiet-river.inbox.example.com`。

邮件路由只看 SMTP 信封中的 `RCPT TO`，不依赖邮件正文里的 `To` 头。收件域名没有被任何人绑定时，服务在 `RCPT TO` 阶段直接以 `550` 拒收，发件方会收到退信；绑定生效后立即开始收信，无需重启。群聊消息会被忽略，机器人管理操作只在私聊中生效。

域名在**整库范围内全局唯一**：一个域名只能属于一个 (App, 用户)。已被任何人占用的域名（包括其它 App 的用户）无法再次绑定，回执只提示“已被占用”，不会泄露占用方是谁。用户身份是 `(App_ID, open_id)` 二元组，同一个 `open_id` 出现在两个 App 中就是两个互不相干的用户，各自的域名、屏蔽名单、语言偏好与广播权限完全隔离。

### 文本命令

菜单和卡片是主要入口，也可以在私聊中使用命令：

| 命令 | 作用 |
| --- | --- |
| `/help` | 打开帮助 |
| `/list` | 查看已绑定域名 |
| `/bind example.com` | 绑定域名 |
| `/dismiss example.com` | 解绑域名 |
| `/blocks` | 管理屏蔽名单 |
| `/unblock_sender sender@example.com` | 取消屏蔽发件人 |
| `/unblock_domain example.com` | 取消屏蔽发件域名 |
| `/unblock_receiver name@example.com` | 取消屏蔽收件地址 |
| `/lang zh` 或 `/lang en` | 切换语言 |
| `/send_all 消息内容` | 管理员广播（只发给当前 App 的用户） |

## 配置参考

完整字段见 [`config-simple.json`](config-simple.json)。数值字段省略或设为 `0` 时使用默认值，设为负数时启动失败。

### 全局字段（`apps` 之外）

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `default_lang` | 必填 | `zh` 或 `en` |
| `data_dir` | `DATA_DIR` 或当前目录 | SQLite 数据目录 |
| `mailin.host` | `0.0.0.0` | SMTP 监听地址 |
| `mailin.port` | `25` | SMTP 监听端口 |
| `mail_domain` | 取 App_ID 最小的 App 的 `mail_domain` | 仅作为 SMTP 问候主机名 |
| `max_message_bytes` | `26214400` | 整封邮件上限，默认 25 MiB |
| `max_attachment_bytes` | `20971520` | 单个附件上限，默认 20 MiB |
| `max_attachments` | `20` | 单封邮件最多处理的附件数 |
| `max_card_bytes` | `30000` | 单张消息卡片 JSON 上限 |
| `smtp_read_timeout_seconds` | `60` | SMTP 读超时 |
| `smtp_write_timeout_seconds` | `60` | SMTP 写超时 |
| `max_recipients` | `100` | 单次 SMTP 会话的最大收件人数 |
| `max_connections` | `100` | 同时保持的 SMTP 连接总数上限，超出时回复 `421` 并断开 |
| `max_connections_per_ip` | `10` | 同一来源 IP 同时保持的 SMTP 连接数上限，超出时回复 `421` 并断开 |

这些字段只能放在顶层。若把它们写进某个 `apps[]` 元素，该键会被忽略，并在启动日志中输出一条包含 App_ID 与被忽略字段名的告警。

### `apps[]` 字段（每个 App 一份）

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `id` | 必填 | App_ID，数据归属与日志标识；小写 `a-z0-9-_`，长度 1..64，不可重复 |
| `name` | 空 | 可选显示名，长度 0..64，仅用于日志与文档 |
| `platform` | 必填 | `feishu` 或 `lark`，决定 API 基址与 WebSocket 接入地址 |
| `mail_domain` | 必填 | 该 App 的 MX 目标，用于绑定回执中的 MX 指向提示 |
| `default_mail_domain` | 同 App 的 `mail_domain` | 该 App 自动分配域名的父域 |
| `app_id` | 必填 | Lark_App_ID，形如 `cli_...`，仅用于鉴权 |
| `app_secret` | 必填 | 该 App 的 App Secret |
| `verification_token` | 空 | 长连接模式可留空 |
| `encrypt_key` | 空 | 长连接模式可留空 |
| `admin_open_id` | 空 | 该 App 可执行广播的用户 `open_id`，格式为 `ou_...`；留空则该 App 无广播能力 |
| `upload_url` | 空 | 该 App 的 Cloudflare Worker 地址，请使用 `https://` |
| `upload_token` | 空 | Worker Bearer Token，必须与 `upload_url` 同时设置 |

`apps` 元素数量为 1..64。清单之外的键会被忽略，不影响启动。

数据目录的取值优先级为：`data_dir` > 环境变量 `DATA_DIR` > 当前目录。Docker 镜像已经设置 `DATA_DIR=/data`。

### 旧格式字段对照与移除计划

旧版单 App 配置把凭据字段放在顶层。为了让旧配置文件升级后仍能启动，加载器保留了两种回退：

- **整体合成**：配置文件中没有 `apps` 字段（或其值为 `null`）时，由顶层字段合成**恰好一个** App，其 `id` 为 `"default"`，因此自动继承旧库的既有数据。
- **逐字段填充**：`apps` 存在但某个 App 的下表字段为空（缺失、为 `null`、或去空白后为空串）时，用顶层同名字段填充。

| 旧版顶层字段（Global_Config） | 新格式对应字段 | 回退行为 |
| --- | --- | --- |
| `platform` | `apps[].platform` | 同名填充；两处都为空则启动失败，不默认 `feishu` |
| `mail_domain` | `apps[].mail_domain` | 同名填充；顶层的 `mail_domain` 同时仍作为 SMTP 问候主机名保留 |
| `default_mail_domain` | `apps[].default_mail_domain` | 同名填充；仍为空则取该 App 的 `mail_domain` |
| `app_id` | `apps[].app_id` | 同名填充 |
| `app_secret` | `apps[].app_secret` | 同名填充 |
| `verification_token` | `apps[].verification_token` | 同名填充 |
| `encrypt_key` | `apps[].encrypt_key` | 同名填充 |
| `admin_open_id` | `apps[].admin_open_id` | 同名填充 |
| `upload_url` | `apps[].upload_url` | 同名填充 |
| `upload_token` | `apps[].upload_token` | 同名填充 |

`apps[].id` 与 `apps[].name` **永不回退**：`id` 缺失或非法一律启动失败。

**这些回退是临时兼容能力**，只为平滑升级而存在。每次触发回退，启动日志都会按 App_ID 升序输出弃用告警，每条包含 App_ID、本次回退的字段名清单和“临时兼容”的说明（只打字段名，不打字段值）。

**移除计划**：多 App 支持在 `v0.1.0` 引入，旧格式在 `v0.1.x` 全系列继续可用并持续告警；回退能力将在 `v0.2.0` 移除，届时缺少 `apps` 数组或依赖顶层凭据字段的配置会直接启动失败。请在升级到 `v0.2.0` 之前把配置改写为 `apps` 数组格式（把顶层凭据搬进 `apps[0]`，`id` 保留 `"default"` 以继承既有数据）。改写完成的标志是启动日志中**没有任何弃用告警**。

### App_ID 的数据继承语义

App_ID（`apps[].id`）是**人工指定的字符串**，也是数据归属的**唯一依据**。它决定一个 App 能看到哪些数据：

- **沿用即继承**：某 App 的 `id` 与数据库中既有行的 `app_id` 相同时，该 App 继承这些行的全部内容——域名归属、默认域名、三类屏蔽名单、语言偏好、广播任务。更换 Lark 凭据（`app_id` / `app_secret`）、改 `platform`、改 `mail_domain` 都**不影响**继承关系。
- **换用即新开**：把某个 App 的 `id` 改成数据库中尚未出现的值，等价于给它开一个空数据空间。原 App_ID 名下的数据不会被自动搬迁、改归属或删除，而是成为 Orphan_App_ID 数据被保留，并在每次启动时告警。
- **旧库升级归属 `"default"`**：迁移会把旧库全部既有数据的 `app_id` 写为 `"default"`。因此升级后若要继续使用这些数据，配置中**必须保留一个 `id` 为 `"default"` 的 App**；把它改成别的值就是主动放弃继承。
- **按字节比较**：App_ID 精确按字节比较，不做大小写折叠，也不做 Unicode 规范化。`Team-A` 与 `team-a` 会是两个各自持有独立数据的 App。为消除这类歧义，配置层**只接受小写形态**（`a-z`、`0-9`、`-`、`_`），出现大写字母、点号或非 ASCII 字符会直接启动失败。

### Orphan_App_ID

**Orphan_App_ID** 指出现在数据库中、但当前配置的 App_ID 集合里不存在的 `app_id`。常见来源是改了某个 App 的 `id`、从 `apps` 中删掉了一个 App，或升级后没有保留 `id="default"` 的 App。

系统对它的处理是：

- 启动时扫描各表 `app_id` 的并集，为**每个** Orphan_App_ID 输出一条告警日志，内容包含该 App_ID 与它在 `domain_user` 中的行数，形如：

  ```text
  startup: WARNING: orphan app_id owns data but is not configured; its data is kept, never deleted and never reassigned: app=old-team domain_rows=7 reason=app_not_configured
  ```

- **默认保留，不删除**：这些数据原样留在库里，不会被改归属到任何其它 App_ID。它们的域名仍占用全局唯一的 `domain` 主键，所以在清理之前，任何 App 的用户都无法绑定这些域名。
- 看到该告警时先确认是不是配置写错了。把 `id` 改回原值即可恢复继承，数据完好无损。

**手工清理步骤**（确实不再需要这些数据时）：

1. 停止服务：`docker stop lark-forsaken-mail`。
2. 备份整个 `data` 目录，包括 `mail.db`、`mail.db-wal` 和 `mail.db-shm`。
3. 打开数据库并开启外键强制（`domain_user` 的删除靠级联清理 `default_domain`）：

   ```bash
   sqlite3 data/mail.db
   ```

   ```sql
   PRAGMA foreign_keys = ON;
   BEGIN;
   -- 把 'old-team' 换成告警日志中的 App_ID
   DELETE FROM domain_user    WHERE app_id = 'old-team';  -- 级联删除 default_domain 的对应行
   DELETE FROM block_sender   WHERE app_id = 'old-team';
   DELETE FROM block_domain   WHERE app_id = 'old-team';
   DELETE FROM block_receiver WHERE app_id = 'old-team';
   DELETE FROM user_settings  WHERE app_id = 'old-team';
   DELETE FROM broadcast_job  WHERE app_id = 'old-team';
   COMMIT;
   ```

4. 重启服务，确认该 App_ID 的告警不再出现。

**清理对域名全局唯一性的影响**：清理后这些域名在整库范围内变为未占用，此后**任意 App 的任意用户都可以重新绑定它们**。这是域名全局唯一性的直接推论。清理前务必确认这些域名的 MX 指向与投递预期，否则可能出现“域名被别人绑走、邮件投给了另一个人”的情况。

### 跨平台混部

同一次部署可以混合 `feishu` 与 `lark` 两种 `platform`：每个 App 各自声明自己的 `platform`，加载器据此为它单独确定 API 基址与 WebSocket 接入地址，两者互不影响。上文的示例配置就是一个 `feishu` App 加一个 `lark` App。

混部时注意：

- 每个 App 需要在**它对应的开放平台**分别创建应用（飞书 `open.feishu.cn`，Lark `open.larksuite.com`），并分别完成最小权限申请、事件订阅和机器人菜单 `event_key` 配置。两个平台的应用凭据不通用。
- 按上面的「逐 App 检查清单」逐个核对，不要假设在一个平台配好的东西在另一个平台自动生效。
- `platform` 区分大小写，只接受 `feishu` 和 `lark`，且没有默认值。

### 连接配额

**App 数量与 WebSocket 连接数是一比一的关系**：每个 App 各自维持一条到自己平台的长连接，`apps` 里有 N 个 App，进程就会建立并常驻 N 条 WebSocket 连接。

由此带来两点约束：

- **开放平台连接配额**：长连接数按应用计入开放平台的配额。多个 App 属于不同的 Lark 应用，各自占用各自应用的配额；不要用同一套 Lark 凭据（相同的 `apps[].app_id`）去配多个 App，那会让同一个应用占用多条连接并可能触发配额限制。
- **进程内存占用**：每个 App 都有独立的 Bot、Sender、上传器与相关缓存，进程内存占用随 App 数量近似线性增长。`apps` 上限为 64，但在小内存机器上部署几十个 App 前，请先按单 App 的实测内存乘以 App 数量估算。

### 非目标边界

本特性明确**不做**以下事情：

- **SMTP 仍是单监听端口、单问候主机名**：不为每个 App 开独立端口，也不按 App 切换 EHLO 主机名。邮件归属只由收件域名决定。
- **不支持 App 的运行期热增删**：新增或移除 App 需要**重启进程**，配置不会热加载。
- **不提供跨 App 的数据搬迁工具**：无法把某个用户的域名从一个 App_ID 搬到另一个 App_ID，只提供旧库到多 App 结构的一次性自动迁移。
- **不引入公网 HTTP 事件回调**：事件接入始终是每 App 一条 WebSocket 长连接。

## 安全说明

**服务的定位**：只做入站收信。SMTP 端口没有 AUTH，也不转发任何邮件到外部，不会成为开放中继。

**入站限制**：

- 收件人在 `RCPT TO` 阶段就按路由表检查：域名没有被任何人绑定的地址返回 `550 5.1.1`，不记录日志；一封邮件的全部收件人都被拒绝时，对方无法进入 `DATA`，服务不会读入任何邮件内容。被 Orphan_App_ID 占用的域名在 `RCPT TO` 阶段仍会被接受，但邮件不会投递给任何人，只在日志中留下一条带 `reason=app_not_configured` 的告警（见「Orphan_App_ID」一节）。
- 连接数受 `max_connections`（总数）与 `max_connections_per_ip`（单个来源 IP）限制，超出时立即回复 `421 4.7.0` 并断开，正常的发件服务器会稍后重试。
- 单封邮件大小、附件大小与数量、收件人数、读写超时分别由 `max_message_bytes`、`max_attachment_bytes`、`max_attachments`、`max_recipients`、`smtp_read_timeout_seconds` / `smtp_write_timeout_seconds` 限制。
- 服务不做 SPF / DKIM / DMARC 校验，也不做内容反垃圾。需要时请在前面加一层专门的邮件网关，或在防火墙上限制来源。

**投递方式**：邮件解析完成并进入投递队列后，服务立即回复 `250`，再由后台投递到飞书 / Lark，不会因为开放平台响应慢而让对方超时重发。队列已满时回复 `451`，对方稍后重试，不会丢信。代价是没有落盘队列：进程崩溃或被强制结束时，已回复 `250` 但还在队列中的邮件（最多约 20 封）会丢失。正常停止时服务最多用 30 秒投递完队列中的邮件，所以启动命令带了 `--stop-timeout 40`（见「[4. 启动容器](#4-启动容器)」）。

**开放平台调用**：每个 App 的 API 请求有 10 秒超时，附件上传为 2 分钟，开放平台不响应时不会无限期占住投递或广播。

**数据与权限隔离**：

- 域名在整库范围内全局唯一，一个域名只能属于一个 (App, 用户)。已被占用的域名无法再被任何人绑定，不会出现两个用户同时收到同一个域名邮件的情况。
- 用户身份是 `(App_ID, open_id)`，每个 App 的数据、Lark 凭据、上传配置互不可见。广播只发给当前 App 的用户，并且只有该 App 的 `admin_open_id` 能发起。

**凭据**：`app_secret`、`verification_token`、`encrypt_key`、`upload_token` 的值不会出现在任何日志中。`upload_token` 以 Bearer 头发送给 `upload_url`，请为 `upload_url` 使用 `https://`。

**容器**：进程以非 root 用户 `app`（UID/GID `10001`）运行，只额外拥有绑定低端口所需的 `CAP_NET_BIND_SERVICE`（用于 `--network host` 等场景）。

## 升级流程

从单 App 版本升级到多 App 版本时，数据库会自动迁移（给各表加 `app_id` 列，并把既有数据的 `app_id` 写为 `"default"`）。按顺序执行：

1. **备份数据目录**。先停止容器，再备份整个 `data` 目录，必须包含 `mail.db`、`mail.db-wal` 和 `mail.db-shm` —— WAL 中可能还有未 checkpoint 的数据，只拷 `mail.db` 可能拿到不完整的库。

   ```bash
   docker stop lark-forsaken-mail
   cp -a data data.bak-$(date +%Y%m%d)
   ```

2. **改写配置为新格式**（推荐，但不强制）。把顶层凭据字段搬进 `apps[0]`，`id` 填 `"default"`，显式补上 `platform`。填成别的 `id` 等于主动放弃继承既有数据。旧格式此时仍可启动，只是每次启动都会输出弃用告警。
3. **用新版镜像启动，触发自动迁移**。迁移在加载路由映射和监听 SMTP 之前完成，是单事务的全或无操作。

   ```bash
   docker run -d --name lark-forsaken-mail ... ghcr.io/blee0036/lark_forsaken_mail:<新版本>
   ```

4. **校对启动日志**（`docker logs lark-forsaken-mail`），逐项确认：
   - **迁移汇总**：Schema_Version 的变化（`schema_version_from=0 schema_version_to=2`）与七张表各自的迁移行数（`rows_<表名>=N`），行数应与升级前一致；`default_domain` 可能出现 `dropped_default_domain=N`，那是被丢弃的孤儿行，属正常。

     ```text
     db: migration committed schema_version_from=0 schema_version_to=2 rows_domain_user=12 rows_default_domain=5 dropped_default_domain=1 rows_block_sender=8 rows_block_domain=3 rows_block_receiver=0 rows_user_settings=12 rows_broadcast_job=4 duration_ms=37
     ```

   - **App 汇总**：App 总数（`apps=N`）与每个 App_ID 恰好一行的逐 App 汇总。
   - **Orphan 告警**：若出现 `app=default domain_rows=<N> reason=app_not_configured`，说明配置里没有 `id="default"` 的 App，旧数据没有被任何 App 继承。此时应停止服务、把某个 App 的 `id` 改回 `"default"` 再重启；数据仍然完好，没有被删除或改归属。
5. **迁移失败时回退**。迁移是全或无的：失败时数据库的表结构、行内容与 Schema_Version 都与升级前一致，进程以非零码退出，可直接换回旧版镜像启动。若出于任何原因怀疑数据受损，用第 1 步的备份整体替换 `data` 目录：

   ```bash
   docker rm -f lark-forsaken-mail
   rm -rf data && cp -a data.bak-<日期> data
   ```

迁移是幂等的：Schema_Version 已达目标版本时，再次启动会跳过迁移，不做任何写入。

## HTML 邮件在线查看（可选）

[`cloudflare_worker_script/mail-html.js`](cloudflare_worker_script/mail-html.js) 可以把 HTML 正文临时保存到 Cloudflare D1，并在邮件卡片中提供“在浏览器查看”按钮。不配置该功能不会影响正文和附件转发。

1. 创建 D1 数据库并执行：

   ```sql
   CREATE TABLE mail_data (
     id TEXT PRIMARY KEY,
     data TEXT,
     createTime INTEGER
   );
   ```

2. 将 D1 绑定命名为 `DB`。
3. 创建 Worker Secret `TOKEN`。
4. 部署 `mail-html.js`，并给 Worker 配置定时触发器用于清理过期邮件。
5. 在需要该功能的每个 App 上填写：

   ```json
   {
     "apps": [
       {
         "id": "default",
         "upload_url": "https://your-worker.example.workers.dev",
         "upload_token": "与 Worker TOKEN 相同的值"
       }
     ]
   }
   ```

上传配置是按 App 生效的：可以只给部分 App 配置，也可以让多个 App 共用同一个 Worker。Worker 默认保留邮件 7 天，可通过环境变量 `DELETE_MAIL_DAYS` 修改；上传失败不会阻断邮件转发。

## 常见问题

**容器启动后立刻退出**

先运行 `docker logs lark-forsaken-mail`。常见原因是某个 App 的 App ID / Secret 错误、应用未发布、长连接未开启、`apps[].id` 非法或重复、`platform` 缺失或大小写不对、`upload_url` 与 `upload_token` 只填了一个，或宿主机 `25` 端口已被占用。配置类错误的日志里会带上出问题的 App_ID 与字段名。

**机器人在线，但收不到邮件**

依次检查域名 MX、MX 目标的 A/AAAA、云平台安全组、本机防火墙和运营商的 `25` 端口限制。还要确认收件域名已经绑定给**这个 App** 的用户，以及 MX 指向的是该 App 的 `mail_domain`。

**提示“域名已被占用”，但自己的列表里没有它**

域名是全局唯一的，可能被另一个 App 的用户绑定了，也可能属于某个 Orphan_App_ID 的历史数据。前者请联系占用方解绑，后者见上文「Orphan_App_ID」的手工清理步骤。

**邮件正文到了，附件没有到**

检查 `max_attachment_bytes`、`max_attachments` 和该 App 的 `im:resource` 权限。超过限制的附件会被跳过。

**自定义菜单点击无响应**

确认**该 App** 已订阅 `application.bot.menu_v6`，菜单 `event_key` 与文档完全一致，并重新发布应用版本。多 App 部署时容易只给其中一个应用配了菜单。

**启动日志出现 `reason=app_not_configured` 告警**

数据库里有 Orphan_App_ID 数据。见上文「Orphan_App_ID」。

**升级后容器起不来，日志出现 `migration rolled back`**

数据库迁移失败并已整体回滚，库与升级前完全一致。日志行里的 `reason=`、`stage=` 和 `table=` 说明失败的原因、阶段和表，`err=` 是 SQLite 返回的错误。常见原因是数据目录不可写、磁盘已满，或数据库文件被手工改过。处理方法：先按日志排除原因后重启；如需回到旧版本，直接换回旧镜像启动即可，必要时用「[升级流程](#升级流程)」第 1 步的备份整体替换 `data` 目录。

**发件方收到 `550`、`421` 或 `451`**

- `550 5.1.1`：收件域名没有被任何用户绑定。先在机器人里绑定该域名，再让对方重发。
- `421 4.7.0`：连接数超过 `max_connections` 或 `max_connections_per_ip`，对方会自动重试。正常流量也频繁出现时调大这两个值。
- `451 4.3.2`：投递队列已满，或服务正在停止，对方会自动重试。

**日志出现 `permission denied`**

镜像以 UID `10001` 运行。打不开配置文件时，让挂载的 `config.json` 对它可读（`chmod 644 config.json` 或 `chown 10001:10001 config.json`）。打不开数据库时，确认数据目录所在的文件系统允许 `chown`，或者用 `--user` 指定一个能写该目录的用户。

## 开发

需要 Go 1.26 或更高版本（推荐 `1.27.5`）。常用命令：

```bash
go build ./cmd/bot
go vet ./...
go test ./...
# 竞态检测，需要 cgo 和 gcc
CGO_ENABLED=1 go test -race ./...
# 依赖漏洞扫描
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

持续集成在 `.github/workflows/` 下：

- `ci.yml`：推送到 `main` 或向 `main` 提交 PR 时运行 `go build`、`go vet` 和 `go test -race`。
- `docker.yml`：推送 `v*` 标签（如 `v0.1.3`）时构建 `linux/amd64` 与 `linux/arm64` 镜像并推送到 `ghcr.io`，标签为版本号、`主版本.次版本` 和 `latest`。

发布新版本：确认 CI 通过后打标签并推送，例如 `git tag v0.1.3 && git push origin v0.1.3`。

Cloudflare Worker 测试：

```bash
cd cloudflare_worker_script
npm test
```

## License

[MIT](LICENSE)
