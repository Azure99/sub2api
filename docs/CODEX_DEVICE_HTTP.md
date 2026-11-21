# Codex 0.170.0 的 device HTTP 配置与升级

本配置适用于 sub2api API key、自定义 Codex provider、普通 HTTP，以及上游 ChatGPT OAuth 账号的 `device` 模式。账号必须关闭透传：`extra.openai_passthrough` 为 `false`，历史别名 `extra.openai_oauth_passthrough` 也不能为 `true`。WebSocket、透传、setup-token 和其他账号模式不属于这里的使用范围。

## 网关与账号设置

在管理后台设置 Codex 客户端版本为 `0.170.0`、关闭版本自动同步、最低版本为 `0.170.0`，最高版本留空。已有数据库中的显式设置会保留；更换镜像不会自动把旧设置改成这些值。也可以通过现有 `PUT /api/v1/admin/settings` 接口更新以下字段：

```json
{
  "openai_codex_user_agent": "codex_cli_rs/0.170.0 (Ubuntu 24.4.0; x86_64) xterm-256color (codex_cli_rs; 0.170.0)",
  "openai_codex_client_version": "0.170.0",
  "openai_codex_version_auto_sync_enabled": false,
  "min_codex_version": "0.170.0",
  "max_codex_version": ""
}
```

为目标 OpenAI OAuth 行选择 `device` 模式，确认代理可用并关闭透传。shadow 行引用的父账号也必须使用 `device` 模式；这是本配置的支持要求，服务不会主动拒绝父账号使用其他模式的组合。device 使用系统已有的每行 seed 派生 installation；同行不同 API key 或客户端 HOME 使用同一 installation，session、thread、turn 和 cache 引用保持各自的原生关系。不要通过复制账号的 seed 合并设备边界。服务端保留管理业务，不会把客户端的 OS、目录、shell 或权限改写成统一环境。

普通 device HTTP 出口使用固定 CLI 0.170.0 TLS 参数和该行的基础设施 Cookie。现有辅助请求 factory 也统一使用固定 170 TLS profile；Cookie 只用于允许的 ChatGPT 域，`auth.openai.com` 不收发该行的 Cookie。direct、HTTP CONNECT 与 SOCKS5 分别沿用普通出口对应路径的 TCP 参数，SOCKS5 保留自身默认。HTTP 与 SOCKS5 代理可用；HTTPS 代理在这条出口上会明确失败，不退到普通 TLS。Responses 正文继续使用 zstd；普通 `400 Bad Request` 不触发取消压缩或同体重试。普通 device HTTP 的 Responses（含各桥接入口）及 input_tokens/count_tokens 出口移除下游 `Accept-Language`。

## 最低版本设置读取失败

符合前置版本门识别条件的 OpenAI/Composite 组 Codex 请求，在没有未过期成功缓存、且最低版本设置真正读取失败时使用本发行内置 CLI 基准 `0.170.0`，并在服务端记录 warning。因此 0.169 被拒绝，0.170 与更高版本继续准入。此门发生在账号选择前，也会影响组内 off 或 API-key 上游行，不只影响 device 行。

正常读取仍服从管理员设置，显式空值或设置不存在仍禁用门；其他五个策略键的错误不会触发此回退。管理员若提高最低版本至 0.171，故障期可能放行原本应拒绝的 0.170；若降低至 0.169 或禁用，故障期会临时拒绝 0.169。此规则不能保证读取故障时仍执行管理员最近配置的更高最低版本。

已有成功缓存继续有效至原 60 秒 TTL。失败结果不缓存，恢复后的下一请求重新读取配置。沿用原 singleflight 和一次装载的 5 秒数据库预算；持续故障时每次后续调用会重新装载六个策略键，并发装载仍合并。原策略 getter 的调用者也受查询频率变化影响，每次最低值 getter 收到读取错误都会记录 warning，没有新增日志限流。客户端不返回数据库错误细节。

## 客户端配置

在 API key 的使用说明中选择 OpenAI、Codex 普通 HTTP、API Key 模式。先执行导出的终端命令设置 `SUB2API_API_KEY`，再保存 `config.toml`。Windows 使用导出的 PowerShell 命令；环境变量必须存在于启动 Codex 的进程环境中。该路径不需要把 key 写入 `auth.json` 或 `config.toml`。

导出配置保留当前模型和目录选项，并推荐以下行为：

- `env_key = "SUB2API_API_KEY"`、`requires_openai_auth = false`、`supports_websockets = false`。
- `supports_standalone_web_search = true`，搜索默认 `cached`，可改成 `live` 或 `disabled`。Codex 在完全网络权限下可能将 `cached` 提升为 `live`，所以 `cached` 不能用来保证只访问索引缓存。严格 native device 不根据历史 `web_search_call` 补写搜索工具，保留当前搜索关闭语义。
- 关闭 analytics、启动更新检查、runtime 和 async compaction，保留前台 remote compaction V2。插件沿原生默认；推荐文件不配置 OTLP。合并已有配置时，应同时检查原有 analytics、OTLP、runtime 和插件设置。
- 纯 API key 配置关闭 `image_generation`，不提供内置 `image_gen`。文件 ID 音频不属于此配置已支持的完整链路。

远程目录和下载到本地的目录继续使用既有选择。远程目录保留原有按需获取、60 秒 fresh 和 5 分钟 stale 策略及响应头过滤，不通过 Responses ETag 续期。Codex 的目录请求有 5 秒预算；冷目录或慢上游可能使当次客户端目录获取失败。最低版本限制不等于任意更高版本的新能力都已经验证。

分组固定目录源实际获取时，若所选账号是 device shadow、凭据来自普通 OAuth 父账号，则要求该次已解析的父账号快照为 active。这同时适用于普通模型列表和 Codex 目录；父账号为 error、disabled 等非 active 状态时，在发送请求前返回本地错误。仅有该固定来源、没有可用缓存且关闭 scheduler fallback 时，公开目录返回 HTTP 503。父账号仍为 active 时，其临时冷却和本地账号自动暂停期限不阻止此次目录获取；这里的本地期限是顶层 `Account.ExpiresAt`，不是 token 到期字段。

fresh 缓存仍可直接返回，stale 缓存仍先返回旧内容并在后台按该次快照检查获取资格。缓存和 singleflight 继续由普通、固定源及管理入口共享，因此同一次共享获取的结果或错误可被其他入口复用。检查以后发生的状态变化和已发出的请求不被撤回，不能把父账号变为非 active 理解为所有目录出口即时停止发送。普通管理入口、scheduler fallback、非 device 行、direct 行和 Agent Identity 不主动执行这项父账号检查；多固定源部分成功和显式 fallback 继续沿用原有处理。

## 请求、状态与刷新

只有原生 Codex HTTP 请求实际选中 device OAuth 行时，网关才保留本配置支持的原生字段、具名工具输出、namespace、Lite 和前台 V2 控制项。Codex 170 的 `execution: "server"` 工具搜索项保留原有 `call_id`，不要求客户端调用配对。审核、准入、会话散列仍使用网关既有正文视图，部分校验在选中账号后发生。若排队时已发送 SSE 心跳，后续错误通过 `response.failed` 返回，HTTP 状态已不能更改。

严格 native device 原样发送工具输入 schema、用户输出 schema、工具名称和 minimal，不执行工具输入 schema 的兼容修正或拒绝后修正重试，不执行工具 alias 转换或反向改名，也不额外注入 Spark 图片限制 instructions。工具 schema 由 OpenAI 上游接受或拒绝，非 strict 请求继续沿用官方兼容处理，D2 密文恢复不变。verbosity 比较客户端入站模型标识与本次实际 OpenAI 模型标识，忽略首尾空白；未发生实际模型切换时保留，切换后沿用既有兼容处理。前台 V2 compact fallback 的每次重试也重新比较；若最终回到客户端原模型，会恢复本次入站的原始 verbosity。

严格 native device 原样保留 reasoning.content，不在首发前删除，也不因该字段的数组长度或 null 拒绝而删除后重试。正常 reasoning 带非空 encrypted_content 时保留 ID；没有可用密文时仍删除 ID。

在上述 strict 普通 OAuth/device HTTP 路径中，custom_tool_call_output 保留 ctco_ 前缀且不超过 64 字节的原生 ID；实际凭据来源为 Agent Identity（包括其 shadow）时不新增这项例外。既有 Lite 和其他 ID 规则不变。密文恢复仍按类型清理，独立工具输出的 ID、call_id 和 output 不因 reasoning 密文被拒而删除。

普通 Responses（含前台 V2）在下游取消后沿用官方有界读取，以收集已发请求的晚到 usage。默认总预算为 180 秒，收到字节不重置该总预算；普通账号、用户和 API key 并发槽位可先随下游取消释放，上游请求、reader 和 handler 仍可继续到完成或预算结束。因此网关的上游取消时机可能晚于原生直连，也不保证所有异常都能取得 usage。客户端无需等待自然 EOF 才能结束。

下游回带的 turn-state 只接受本进程实际下发、来自同一本地行和同一 OAuth owner 的具体 blob。Messages 桥接内部缓存的 turn-state 另按同一本地行和同一 OAuth owner 复用，同 owner 正常刷新 token 后保留；它不登记为已向原生客户端交付的状态。部分迟到的新状态无法在已提交的响应头中下发。Cookie、turn-state 溯源和失效密文记录为进程内状态，重启后丢失；持久 seed 派生的 installation 保持稳定。本配置面向单实例，不提供跨实例状态共享。

上游明确返回 `invalid_encrypted_content` 等已识别密文错误时，网关按本次请求批量登记受支持密文的摘要，并在尚未输出语义响应时最多恢复一次；上游错误没有逐项定位，因此也可能连带移除有效密文。reasoning 移除顶层密文和 `content: null`，严格 native device 同时移除 ID，保留其余字段，仅剩 `type` 的骨架删除；旧 compaction、compaction_summary 与 context_compaction 检查点整项移除，会损失其承载的历史。有明文的 message、function_call、custom_tool_call 仅移除顶层 replay 密文。嵌套 task/tool 密文和 `encrypted_function_args` 不做猜测转换。后续请求只预清同一行、同一 owner 下已登记的失效密文。已输出后不会重放请求。

device refresh 发送原生 JSON 与实际 refresh reason，使用 `Content-Type: application/json`，不发送旧 scope；RT 端点最多 45 秒，并继承调用方更短的预算，后台总预算不扩大。轮换后的 token 先可靠保存，再执行已有资料和隐私业务。条件持久化会拒绝覆盖重新授权、代理绑定 ID 或认证方式变化后的凭据和刷新状态。上游已经消费 RT 而本地持久化失败时，可能仍需重新授权，不能通过重复使用旧 RT 保证恢复。device 条件写与调度 outbox 原子保存，调度快照由现有 worker 异步更新；成功清冷却后不保证立即可调度，worker 失败时没有固定恢复时限。既有的普通账号更新、重新授权和受限管理 refresh 提交后发布仍可能晚到覆盖调度缓存，令数据库中健康的账号暂时不可选；已消费的 outbox 不会因此自动补发。周期重建默认每 300 秒执行且可关闭，因此没有统一的恢复时限。

## 上游结果归属与自动用卡

普通 device HTTP 请求把实际发送的 bearer 和所选账号关系传给后续状态写入。额度、处罚、模型限流和计数属于已确认的稳定 owner：同 owner 正常轮换 token 后，在途旧请求的这些事实仍可生效；无法确认 owner 时按完整凭据匹配。认证错误（包括既有分类器明确识别的认证 403）和成功后的账号恢复始终核对实际发送的 AT，同 owner 换 AT 后，旧结果也不能封禁或恢复新 AT 的状态。跨 owner、代理绑定 ID、认证方式或父子关系变化时，旧结果停止写入当前账号。workspace 联动仍按既有 workspace 业务规则传播。来源比较只识别既有代理绑定 ID；同一代理记录的端点或认证参数被修改时，旧结果不会因此失配，也不保证该记录的实际出口始终相同。

device OAuth 的本地持久阈值暂停按锁内当前账号保存的 quota 重算，并使用当时的账号及父凭据来源发布调度状态；本轮不改变管理改绑时既有 quota 的继承或清空语义。

缺少主 `chatgpt_account_id` 时，额度接口以 `organization_id` 作为 workspace，来源校验也按这个有效 workspace 保护；org-only 改绑会停止旧结果，包括未发送此额度 workspace 的普通 Responses，但不会因此把 org-only 认作已确认稳定 owner。主字段有效时，仅无关 `organization_id` 变化不改变该归属。device refresh 的 token、metadata、错误与冷却条件写，以及辅助请求前的检查也使用此有效 workspace；本次成功 token 条件写新学到的主 workspace/user 继续作为后续固定来源。

自动用卡的额度查询与实际消费任一使用本配置的普通 ChatGPT OAuth device 来源时，两者必须匹配已确认的稳定来源；同 owner 的正常 token 轮换可以继续，owner、有效 workspace、代理绑定 ID 或模式变化时停止消费。查询没有来源而实际消费已转为该 device 来源时同样停止，且不写入无来源失败状态。双方均未使用该来源和手动用卡保留既有行为。邀请资格查询与实际发送也在任一使用该来源时比较稳定来源，失配时停止发送。

自动用卡继续使用数据库现有的防重复消费记录和原结果 JSON。消费来源的摘要、原始结果码和重置窗口数只保存在本进程内存中；同一次消费的重复执行只有在内存结果仍存在、且当前来源匹配时才继续账号恢复和后续额度查询。来源缺失、变化或读取失败时停止后处理，不从当前账号猜测原消费来源，也不再次消费来补齐信息。重启、崩溃或内存清理可能丢失这些信息；旧数据库记录也没有来源信息，此时需要人工恢复，没有自动补偿。数据库防重复消费的原有期限和行为保持。

## 刷新后的资料和隐私请求

成功 device refresh 的辅助处理固定使用本次 token CAS 的来源与本次新 credentials。每次 accounts/check、必要的 subscriptions 和 privacy 发出前，直接读取持久账号，核对 AT、RT、ID token、workspace/user、代理绑定 ID 以及可刷新 device 模式；JWT 不能确认所选 workspace/user 时仍只执行 privacy，并先做同样核对。来源变化或读取失败会记录日志，停止本轮剩余步骤并跳过整个 metadata 条件写；已持久化的 token 保留，不因为这次停止重新消费 RT、封禁账号或新增冷却。正常来源下，原有业务顺序和上游 HTTP 失败的 best-effort 处理保持。

辅助请求和 metadata CAS 始终使用固定来源；调用者已有的最新账号、以及步骤核对成功读到的较新账号，另作为 knownLatest 返回依据。最终持久读取失败或提前退出时保留这一已知快照，不退回较旧的刷新来源。它不保证发现尚未成功读取的更新；新核对若已经观察到跨 owner 变化，会使既有 state-changed 检查生效。

每次成功刷新后处理新增 1–3 次完整 `GetByID`，direct privacy 为 1 次。现有账号读取还加载代理和分组关联，绑定这些关系的行三步可能多 12 次 SQL 读取。暂时的数据库或关联读取失败会主动跳过本轮尚未完成的资料和隐私，没有自动补偿任务。内部 helper 可以再次执行，不代表公开接口提供不消费 RT 的重跑：公开 forced 管理刷新通常再次消费当前 RT，未过期的 provider 请求不会自动补跑后处理。

步骤核对只在已经观察到来源变化时阻止后续请求；检查和发送之间仍有竞争窗口，已发出的请求及其远端副作用不能撤回。metadata CAS 继续承担本地写入保护；阶段前核对不提供全局取消或远端无副作用的保证。

管理入口的反馈取决于其原有调用边界，并不统一表示资料和隐私全部完成：

| 入口 | 反馈 |
| --- | --- |
| 普通单账号管理、OpenAI 专用管理 | 本次 device refresh 的最终检查观察到跨 owner、代理绑定 ID、认证模式变化或账号不再符合 device refresh 资格时，返回 `OPENAI_OAUTH_REFRESH_STATE_CHANGED`（HTTP 409）；同 owner、同模式换 token 仍可 HTTP 200。 |
| 批量管理 | 把该账号的错误计入单项 failed，不把整批响应改成 409。 |
| CRS | 记录 device refresh 错误，沿既有 best-effort 同步反馈。 |
| 受限管理 | 事务提交后 callback 中发生变化仍可 HTTP 200，正文只有 id/status；这不是隐私设置成功的证明。 |
| provider | 使用内部 state-changed 检查，错误沿 Forward 原有失败收尾；内部错误的 409 不等于 Responses 公共 HTTP 409 合同。 |
| 后台刷新 | token 已持久化后的资料/隐私失败不因此重试 RT、封禁账号或新增冷却；外层 context 取消仍沿既有错误处理。 |

## 从旧交付单向升级

1. 进入维护窗口，暂停下游请求及受影响的 OpenAI 出口，沿用现有专用代理或部署网络操作。备份并继续使用原 PostgreSQL、Redis、`/app/data` 和部署配置，包括 `JWT_SECRET`、`TOTP_ENCRYPTION_KEY`，保留账号行 ID、seed、代理、分组及 API key。检查实际展开的 Compose、数据库权限、锁和容量；核对空分组及历史/已删除分组。官方 migration 246 按分组生效，没有正在使用的 Gemini 或 Antigravity 账号也不能代替分组检查。
2. 旧服务仍运行时，通过上述现有 `PUT /api/v1/admin/settings` 保存五个版本设置，再以 `GET` 回读确认。旧服务仍使用 162 TLS，预写 canonical 不构成原子切换；新服务后台 refresh 可能在管理接口可用前出站，因此不能先启动新服务再首次配置版本。
3. 完全停止旧服务，再恢复受影响的 OpenAI 出口，随后使用固定候选镜像和正常 entrypoint 启动，执行官方 migration；不改历史 SQL 或 checksum，不增加自定义 schema。若迁移中途失败，解决实际错误后继续用同一候选完成升级。
4. 复核五个版本设置、device、代理及两个透传字段；验证 0.169 客户端在转发前被拒绝，0.170 与更高版本正常准入，device 目录协商为 0.170.0，再验证工具续轮、前台 V2、搜索和刷新，最后恢复下游请求。旧 v25 缓存自然 miss，继续使用官方 v28，不迁移旧缓存正文。镜像升级保留旧显式设置，不重新初始化部署状态。

稳定标识、TLS 参数相同和请求成功只能说明这些可观察行为，不能证明 OpenAI 上游将所有请求归为同一物理设备。使用说明中的推荐配置不会强制控制客户端插件、遥测或任意第三方网络出口。
