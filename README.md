# lark_forsaken_mail

把发往你自有域名的邮件（SMTP）实时转发到 **飞书 / Lark** 的自托管小服务。它在 `:25` 接收邮件，解析后以**交互式消息卡片**推送给对应用户，并支持域名绑定、发件人 / 域名 / 收件人屏蔽、管理员广播、可选的「在浏览器查看原始 HTML」等能力。

交互以**机器人自定义菜单**和 **Card 2.0 卡片 / 表单**为主，文本命令仅作私聊下的兼容补充。

> 本项目是 `tg_forsaken_mail_go`（邮件 → Telegram）的移植与重构，交互渠道整体替换为飞书 / Lark。仓库内的 `tg_forsaken_mail_go/` 仅为只读参考，不参与构建。

---

## 目录

- [工作原理](#工作原理)
- [一次部署只服务一个平台](#一次部署只服务一个平台)
- [两平台应用创建与配置](#两平台应用创建与配置)
- [机器人菜单与 event_key 映射表](#机器人菜单与-event_key-映射表)
- [精确最小权限清单](#精确最小权限清单)
- [DNS 模型：`mail_domain` 与 `default_mail_domain` 的分工](#dns-模型mail_domain-与-default_mail_domain-的分工)
- [config.json 字段说明](#configjson-字段说明)
- [运行（Docker）](#运行docker)
- [交互一览](#交互一览)
- [可选：Cloudflare Worker（浏览器查看 HTML）](#可选cloudflare-workerhtml-浏览器查看)

---

## 工作原理

```
发件方 ──MX──▶ 本服务 :25 (SMTP)
                 │ 解析 envelope(RCPT TO[])、MIME、附件
                 │ 按 RCPT 域名归组到用户 open_id，按屏蔽名单过滤
                 ▼
           飞书 / Lark（WebSocket 长连接 + HTTP API）
                 │ 交互式卡片 + 附件文件 + 可选「浏览器查看」按钮
                 ▼
                用户
```

- 邮件路由**只依据信封 `RCPT TO`**，不看 MIME `To`（MIME 头仅用于展示与发件人屏蔽）。
- 接入使用 **WebSocket 长连接**，**无需公网回调地址**；对外只暴露入站 `25/tcp`，对飞书 / Lark 是出站 WSS/HTTPS。
- 技术栈：Go `1.25.0`，`github.com/larksuite/oapi-sdk-go/v3` **v3.9.9**，`github.com/emersion/go-smtp` **v0.21.3**，`modernc.org/sqlite`（纯 Go、免 CGO）。

> 安全提示：`:25` 上的 SMTP 服务**没有 SMTP AUTH**——它作为被 MX 指向的入站收件端，本就不需要发信鉴权。滥用面由读 / 写超时、`max_recipients`、`max_message_bytes` 等上限约束。请勿把它当作对外发信中继暴露。

---

## 一次部署只服务一个平台

飞书（`feishu.cn`）与国际版 Lark（`larksuite.com`）是**两套独立的开放平台**，端点不同。本服务通过配置项 `platform` 在启动时选择端点：

| `platform` | 面向平台 | 开放平台 / 开发者后台 |
| --- | --- | --- |
| `feishu` | 飞书（中国大陆） | `https://open.feishu.cn` |
| `lark` | Lark（国际版） | `https://open.larksuite.com` |

一个运行实例**只服务一个平台**。若两个平台都要用，请分别部署两份（各自的 `config.json`、各自的应用凭据）。

---

## 两平台应用创建与配置

两平台步骤基本一致，差异在于登录的开放平台域名与个别 UI 措辞。请**以官方最新文档为准**（下方各标「核验日期」）。

通用流程：

1. 登录对应平台的开发者后台，创建一个**企业自建应用**。
2. 记录应用凭据 **App ID** 与 **App Secret**，分别填入 `config.json` 的 `app_id` / `app_secret`。
3. 开启**机器人（Bot）**能力。
4. 事件订阅选择 **长连接（WebSocket）** 方式接收事件（**不填**回调 URL）。
5. 订阅以下三类事件（本服务实际注册的就是这三类）：
   - `im.message.receive_v1` —— 接收用户消息（文本命令 / 首次对话）。
   - `card.action.trigger` —— 卡片按钮 / 表单提交回调。
   - `application.bot.menu_v6` —— 机器人自定义菜单点击。
6. 申请权限（见[精确最小权限清单](#精确最小权限清单)）。
7. 配置**机器人自定义菜单**，为五个条目分别填入下表的 `event_key`（见[映射表](#机器人菜单与-event_key-映射表)）。
8. 发布应用版本并在企业内可用；把机器人添加为可单聊对象。
9. 如需管理员广播，把管理员的 `open_id` 填入 `config.json` 的 `admin_open_id`。

> 关于 `verification_token` / `encrypt_key`：在 **WebSocket 长连接**模型下二者是**可选**的（它们用于 Webhook 回调校验 / 事件加密，长连接通道不需要）。若你在后台生成了，可一并填入配置；留空也能正常运行。

### 飞书（feishu.cn）

- 开发者后台：`https://open.feishu.cn`
- 配置：`platform = "feishu"`
- **核验日期：2026-07-22（请以官方最新文档为准）**

### 国际版 Lark（larksuite.com）

- Developer console：`https://open.larksuite.com`
- 配置：`platform = "lark"`
- **核验日期：2026-07-22（请以官方最新文档为准）**

---

## 机器人菜单与 event_key 映射表

机器人自定义菜单（`application.bot.menu_v6`）的每个条目都携带一个开发者自定义的 `event_key`。**在开放平台后台配置菜单时，请为对应条目填写下表中的 `event_key`**——它们必须与代码中的常量完全一致，否则点击不会被识别（未知 / 空 `event_key` 会被安全忽略）。

| 菜单条目 | `event_key` | 触发动作 |
| --- | --- | --- |
| 快速开始 | `quick_start` | 为用户创建（或幂等返回）一个 `<形容词>-<名词>.<default_mail_domain>` 默认可路由域名，回执绑定信息与 MX 指向（`mail_domain`）|
| 我的域名 | `my_domains` | 打开分页的域名列表卡片（含「新增域名」表单入口、逐条「解绑」）|
| 屏蔽管理 | `block_mgmt` | 打开屏蔽管理分类菜单（被屏蔽的发件域名 / 发件人 / 收件人）|
| 帮助 | `help` | 打开分类帮助卡片 |
| 语言 | `lang` | 打开语言选择卡片（中文 / English）|

> 事实来源：`event_key` 常量见 `internal/lark/menu.go`（`menuKeyQuickStart` / `menuKeyMyDomains` / `menuKeyBlockMgmt` / `menuKeyHelp` / `menuKeyLang`），对应动作见 `internal/lark/menu.go` 的 `menuAction` 与 `internal/lark/dispatch.go` 的 `onBotMenu`。这五个 `event_key` 的字符串值与卡片按钮所用的动作字符串刻意保持一致，使「菜单点击」与「等价卡片按钮」走同一套处理逻辑。

---

## 精确最小权限清单

按**最小权限**申请。「接收单聊」优先选更窄的只读单聊权限；只有当你的场景确实需要更宽的消息接收范围时才改用 `im:message`。

| 用途 | 权限（scope） | 说明 |
| --- | --- | --- |
| 接收单聊消息（**必需**，最小） | `im:message.p2p_msg:readonly` | 只读接收单聊消息，满足本服务「私聊命令 / 首次对话」的需要 |
| 接收消息（更宽的**替代**） | `im:message` | 范围更大；仅在无法使用上面的只读单聊权限时选用 |
| 发送消息 | `im:message:send_as_bot` | 以机器人身份发送卡片 / 文本 / 文件 |
| 上传 / 文件资源 | `im:resource` | 发送邮件附件文件消息所需 |
| 机器人自定义菜单 | `application.bot.menu_v6` | 接收菜单点击事件 |
| 卡片回调（事件订阅） | `card.action.trigger` | 接收卡片按钮 / 表单提交回调 |

**明确不申请** `cardkit:card:write`。本服务的卡片更新通过发送新卡片 / 回调 Toast 完成，不需要该写卡权限。

> 分平台核验日期：飞书 **2026-07-22**、Lark **2026-07-22**（权限的确切名称与分组以官方最新文档为准）。

---

## DNS 模型：`mail_domain` 与 `default_mail_domain` 的分工

两个域名配置项**职责完全分离**，不要混用：

| 配置项 | 示例值 | 唯一职责 |
| --- | --- | --- |
| `mail_domain` | `mx.example.com` | **邮件主机名 / MX target**。只出现在两处：给用户的「请把 MX 指向这里」提示，以及 SMTP 问候（EHLO）主机名。**永不用于分配** |
| `default_mail_domain` | `example.com` | **分配用父域名**。「快速开始」在它下面生成 `<随机名>.example.com` 并绑定给用户。**不作为 MX target 提示** |

假设 `mail_domain = mx.example.com`、`default_mail_domain = example.com`，服务器公网 IP 为 `203.0.113.10`，用户自定义域为 `alice.com`：

| 记录 | 示例 | 作用 |
| --- | --- | --- |
| `A` / `AAAA`（`mail_domain`） | `mx.example.com.  A  203.0.113.10` | 让邮件主机名解析到本服务器 IP；该主机名就是下面所有 MX 的 target |
| 通配 `MX`（`default_mail_domain`） | `*.example.com.  MX  10 mx.example.com.` | 让「快速开始」分配出的 `<随机名>.example.com` 能收信——由**服务运营方**一次配好，用户无需操作 |
| 自定义用户域 `MX` | `alice.com.  MX  10 mx.example.com.` | 用户把自有域名的收信指向本服务（提示里给出的 target 就是 `mail_domain`）|

要点：

- 只有 `mail_domain` 需要自身的 `A/AAAA` 指向服务器 IP；它同时充当每条 MX 的 target，无需再为「邮件主机」另起名字。
- 通配 `*.<default_mail_domain>` 的 `MX` 指到 `mail_domain`，覆盖全部快速开始域名。
- 用户绑定的自定义域，把它的 `MX` 指到 `mail_domain`。
- `default_mail_domain` 缺省时回退为 `mail_domain`，退化成拆分前的「单一域名」模型（此时通配记录写成 `*.<mail_domain>`）。
- 确保 `25/tcp` 入站可达服务器。

自检命令：

```bash
# mail_domain（MX target）是否解析到服务器 IP
dig +short A mx.example.com            # 期望：203.0.113.10

# 分配父域下的通配 MX（快速开始域名）是否指向 mail_domain
dig +short MX foo.example.com          # 期望：10 mx.example.com.

# 自定义用户域的 MX 是否指向 mail_domain
dig +short MX alice.com                # 期望：10 mx.example.com.
```

---

## config.json 字段说明

配置为单个 JSON 文件，默认路径 `config.json`（可用 `-config <path>` 覆盖；容器内默认读 `/app/config.json`）。仓库根目录的 `config-simple.json` 是带占位密钥的示例，可复制后修改。

**数值字段的统一语义**：所有带默认值的数值字段遵循「**缺省 / 显式 `0` → 使用默认值；负值 → 启动报错**」。（这也杜绝了「超时被设为 0 = 无超时」的隐患。）例外：`mailin.port` 有自己的默认 `25`，取值须在 `1..65535`。

| 字段 | 类型 | 默认值 | 必填 | 说明 |
| --- | --- | --- | --- | --- |
| `platform` | string | — | 是 | `feishu` 或 `lark`，选择开放平台端点 |
| `default_lang` | string | — | 是 | `zh` 或 `en`；无 locale 线索时的回退语言 |
| `data_dir` | string | `""` | 否 | 数据目录。优先级：`data_dir`（非空）> 环境变量 `DATA_DIR` > 当前目录 `"."`；DB 位于 `<data_dir>/mail.db` |
| `mailin.host` | string | `0.0.0.0` | 否 | SMTP 监听地址 |
| `mailin.port` | int | `25` | 否 | SMTP 监听端口（`1..65535`）|
| `mail_domain` | string | — | 是 | **邮件主机名（MX target）**，如 `mx.example.com`。**只用于两处**：给用户的 MX 记录解析提示、SMTP 问候（EHLO）主机名。**不参与任何域名 / 地址分配**；启动时规范化为小写 punycode |
| `default_mail_domain` | string | 回退为 `mail_domain` | 否 | **分配用父域名**，如 `example.com`。「快速开始」按 `<随机名>.<default_mail_domain>` 生成并绑定默认域名。缺省时回退为 `mail_domain`（与拆分前行为一致）；启动时规范化为小写 punycode，非法值直接启动报错 |
| `max_message_bytes` | int64 | `26214400`（25 MiB） | 否 | 整封邮件字节上限；超出以 SMTP `552` 拒收 |
| `max_attachment_bytes` | int64 | `20971520`（20 MiB） | 否 | 单个附件字节上限；超出跳过该附件（不截断）|
| `max_attachments` | int | `20` | 否 | 附件数量上限；超出的被跳过 |
| `max_card_bytes` | int | `30000` | 否 | 单张卡片 JSON 字节上限；超出触发降级 |
| `smtp_read_timeout_seconds` | int | `60` | 否 | SMTP 读超时（秒）；最终生效值恒为正 |
| `smtp_write_timeout_seconds` | int | `60` | 否 | SMTP 写超时（秒）；最终生效值恒为正 |
| `max_recipients` | int | `100` | 否 | 单次会话最大收件人数 |
| `app_id` | string | — | 是 | 应用 App ID |
| `app_secret` | string | — | 是 | 应用 App Secret |
| `verification_token` | string | `""` | 否 | 长连接模型下可选（Webhook 校验用）|
| `encrypt_key` | string | `""` | 否 | 长连接模型下可选（事件加密用）|
| `admin_open_id` | string | `""` | 否 | 唯一广播管理员的 `open_id`（须形如 `ou_...`）；留空则不启用广播管理 |
| `upload_url` | string | `""` | 否 | 可选 Cloudflare Worker 上传端点；**必须与 `upload_token` 同时设置或同时留空** |
| `upload_token` | string | `""` | 否 | 上传鉴权 Bearer token；与 `upload_url` 配对 |

> 事实来源：字段定义见 `internal/config/config.go`（`fileConfig` 结构体的 JSON tag）与默认值常量；示例见根目录 `config-simple.json`。经核对，**`config-simple.json` 的字段与 `config.go` 完全一致，未发现差异**。

数值语义示例（伪代码）：

```go
// v: 配置读入值；def: 默认值
if v < 0 { return error }   // 负值：启动报错
if v == 0 { return def }    // 缺省或显式 0：用默认值
return v                    // 正值：原样使用
```

---

## 运行（Docker）

### 推荐镜像

```
ghcr.io/blee0036/lark_forsaken_mail:latest
```

由 [`.github/workflows/docker.yml`](.github/workflows/docker.yml) 在推送版本 tag（`v*`）时构建并发布到 GitHub Container Registry，**多架构**（`linux/amd64` + `linux/arm64`），无需自行 `docker build`。

```bash
docker pull ghcr.io/blee0036/lark_forsaken_mail:latest
```

可用 tag：

| Tag | 含义 |
| --- | --- |
| `latest` | 最新一次版本 tag 构建（仅 tag 构建会更新它）|
| `x.y.z` | 精确版本（对应 git tag `vx.y.z`，如 `0.0.2`），**生产环境建议固定到这一级** |
| `x.y` | 该 minor 系列的最新补丁版 |

> 若 `docker pull` 报 `unauthorized` / `denied`，说明该 GHCR 包仍是私有的：仓库维护者到 GitHub Packages 页面把 package 可见性改为 public，或使用方先 `docker login ghcr.io`（用户名 = GitHub 账号，密码 = 具备 `read:packages` 的 PAT）。

镜像内已内置示例配置到 `/app/config.json` 并声明数据卷 `/data`（`ENV DATA_DIR=/data`），默认命令为 `./bot -config /app/config.json`，暴露端口 `25`。

### 启动命令

**唯一推荐的启动命令**——挂载**只读**的 `config.json` 覆盖镜像内示例，并挂载**整个数据目录**到 `/data`（这样 `mail.db` 及其 `-wal` / `-shm` 一并持久化）：

```bash
docker run -d --name lark-forsaken-mail \
  --restart unless-stopped \
  -p 25:25 \
  -v "$(pwd)/config.json:/app/config.json:ro" \
  -v "$(pwd)/data:/data" \
  ghcr.io/blee0036/lark_forsaken_mail:latest
```

Windows PowerShell 下把 `$(pwd)` 换成 `${PWD}`：

```powershell
docker run -d --name lark-forsaken-mail `
  --restart unless-stopped `
  -p 25:25 `
  -v "${PWD}/config.json:/app/config.json:ro" `
  -v "${PWD}/data:/data" `
  ghcr.io/blee0036/lark_forsaken_mail:latest
```

说明：

- `-p 25:25`：对外仅暴露入站 SMTP；对飞书 / Lark 是出站 WSS/HTTPS，无需额外入站端口。
- `config.json:/app/config.json:ro`：以只读方式挂载你的配置，覆盖镜像内置的占位示例。
- `data:/data`：挂载**整个数据目录**（而非单个文件），确保 SQLite 的 `mail.db`、`mail.db-wal`、`mail.db-shm` 都落在宿主机卷上。

**容器重启后绑定仍在**：因为数据库在 `/data` 卷上持久化，重启 / 重建容器后，用户已绑定的域名、屏蔽名单、语言偏好、广播任务状态都保留。验证：

```bash
# 记下当前 DB 修改时间与大小
ls -l ./data/mail.db
docker restart lark-forsaken-mail
# 重启后同一文件仍在、数据未丢失；用户在飞书里「我的域名」仍能看到之前的绑定
ls -l ./data/mail.db
```

---

## 交互一览

交互**以菜单 + 卡片为主**：优先用机器人自定义菜单和卡片上的按钮 / 表单完成操作，就地更新卡片或以 Toast 反馈，不刷屏。

- **机器人菜单**：快速开始 / 我的域名 / 屏蔽管理 / 帮助 / 语言（见[映射表](#机器人菜单与-event_key-映射表)）。
- **卡片交互**：绑定域名表单、域名列表分页与解绑二次确认、屏蔽 / 解除屏蔽、帮助分类、语言切换、管理员广播确认。
- **邮件卡片**：转发的邮件卡片上带「屏蔽发件人 / 屏蔽发件域名」等按钮，以及（若配置了上传）「在浏览器查看」按钮。

**文本命令为次要入口，且仅在单聊（私聊 `p2p`）中生效**（群聊消息被忽略）。命令容忍前导 `/`、命令词大小写不敏感：

| 命令 | 参数 | 作用 |
| --- | --- | --- |
| `start` | — | 触发欢迎流 / 欢迎卡片（非可执行命令词）|
| `help` | — | 打开分类帮助卡片 |
| `list` | — | 列出我的域名（分页卡片）|
| `bind` | `<domain>` | 绑定自定义域名 |
| `dismiss` | `<domain>` | 解绑域名（归属校验后删除）|
| `blocks` | — | 打开屏蔽管理菜单 |
| `unblock_sender` | `<email>` | 解除对某发件人的屏蔽 |
| `unblock_domain` | `<domain>` | 解除对某发件域名的屏蔽 |
| `unblock_receiver` | `<email>` | 解除对某收件人的屏蔽 |
| `lang` | `[zh\|en]` | 无参打开语言卡片；带参直接切换 |
| `send_all` | `<消息>` | **仅管理员、仅私聊**：发起广播（先确认后异步发送）|

> 事实来源：命令集见 `internal/lark/commands.go`（`cmdStart` / `cmdHelp` / `cmdList` / `cmdBind` / `cmdDismiss` / `cmdBlocks` / `cmdUnblockSender` / `cmdUnblockDomain` / `cmdUnblockReceiver` / `cmdLang` / `cmdSendAll`）。合法命令即使作为**首条消息**也会先执行，不会被欢迎流吞掉；只有 `start` / 空消息 / 无法识别的输入才进欢迎流。

---

## 可选：Cloudflare Worker（HTML 浏览器查看）

对于富文本 HTML 邮件，可选地把原始 HTML 上传到一个 Cloudflare Worker，卡片上会多出「在浏览器查看」按钮，链接形如 `<upload_url>/mail/<uuid>`。不配置也不影响正文与附件投递。邮件本身的原始 HTML 正文不会再额外生成 `content.html` 文件消息；邮件中原本存在的 HTML 附件仍会正常投递。

脚本见 `cloudflare_worker_script/mail-html.js`。部署要点：

- **D1 表结构**（一次性手动创建）：

  ```sql
  CREATE TABLE mail_data (id TEXT PRIMARY KEY, data TEXT, createTime INTEGER);
  ```

- **TOKEN 密钥**：为 Worker 配置 `TOKEN`（Worker Secret）与 D1 绑定 `DB`。
- **`POST /upload`**：请求头 `Authorization: Bearer <TOKEN>`；请求体为原始 HTML。成功返回 `{ "uuid": "...", "success": true }`。鉴权失败返回 `401`。
- **`GET /mail/<uuid>`**：返回存储的 HTML。缺 `uuid` → `400`；非法 / 未命中 → `404`。
- **定时清理**：定时触发器删除 `createTime` 早于 `DELETE_MAIL_DAYS` 天（Worker 环境变量，可选）的记录；未设置或非正数时默认 **7 天**。
- **安全隔离响应头**（`/mail/<uuid>`）：
  - `Content-Security-Policy: sandbox allow-top-navigation-by-user-activation allow-popups; default-src 'none'; img-src * data:; style-src 'unsafe-inline'`（沙箱化，禁脚本 / 禁表单；允许用户点击触发的页面跳转与 `target="_blank"` 弹出新标签页，仅允许图片与内联样式）
  - `X-Content-Type-Options: nosniff`
  - `Referrer-Policy: no-referrer`

对应的服务端配置：把 Worker 地址填到 `config.json` 的 `upload_url`，把 `TOKEN` 填到 `upload_token`（二者**必须同时设置**）。服务端上传由 `internal/upload` 以 `Authorization: Bearer` 头发起，上传失败或超时不阻塞邮件投递（只是跳过「浏览器查看」按钮）。

> 该 Worker 是从参考项目移植并修正的版本：`/upload` 改用 `Authorization` 头鉴权（不再用会泄漏进日志的 URL query token）；D1 读取改为 `first('data')` 取单列值、未命中干净返回 `404`。
