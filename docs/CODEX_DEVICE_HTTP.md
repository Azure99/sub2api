# Codex 0.177.4 普通 HTTP 推荐配置

本说明对应「API 密钥 → 使用密钥 → Codex CLI → API Key 模式」生成的配置。下游使用 Sub2API API Key 和自定义 `OpenAI` provider，经普通 HTTP 调用网关。上游 ChatGPT OAuth 账号需要由管理员配置为 device、关闭透传和 WebSocket；客户端配置本身不会修改这些账号设置。

使用 Spark 影子账号时，母账号也须配置为 device。

## 从页面取得配置

1. 打开 OpenAI 分组中这条 API Key 的「使用密钥」，保留默认 Codex CLI 和 API Key 模式。
2. 点击「获取目录」。页面沿已有目录选择逻辑，优先使用目录中存在的 `gpt-6.1-sol`，否则选第一个可用模型；`model` 和 `review_model` 使用同一模型。推理强度采用该模型目录中的有效默认值，缺少有效默认值时取其支持的第一个非 `none` 值；没有可用推理强度时不写该项。尚未获取目录时，页面仍显示默认模型示例，因此应先获取目录再复制。
3. 在准备启动 Codex 的终端中执行页面的 Terminal 或 PowerShell 命令，设置 `SUB2API_API_KEY`。从同一窗口启动 Codex，使它继承环境变量。终端命令包含密钥，复制时应妥善保管。
4. 把页面的 TOML 保存到用户配置文件 `~/.codex/config.toml`，Windows 默认位置为 `%USERPROFILE%\.codex\config.toml`。若已设置 `CODEX_HOME`，则保存到 `$CODEX_HOME/config.toml`。合并已有配置时，各顶层字段应放在表声明之前，不要把整份示例追加到某个已有表的末尾。

主推荐配置通过 `env_key = "SUB2API_API_KEY"` 读取密钥，TOML 不包含密钥，不生成 `auth.json`，也不注入图片 actor header。provider 的键和显示名称都是大写 `OpenAI`，这是自定义 provider，不能改为内置的小写 `openai`。它明确设置 `requires_openai_auth = false`、`supports_websockets = false`、`supports_standalone_web_search = true`，并在 `[model_providers.OpenAI.capabilities]` 中设置 `remote_compaction = "v2"` 和 `cyber_access_programs = true`。

推荐配置使用 `web_search = "cached"`，关闭 analytics、启动更新检查、runtime agent instances、async compaction 和内置 image generation。插件保留，配置不添加 OTLP exporter。`cached` 搜索在 Codex 具有完整网络权限时可能被客户端提升为 `live`；这是 Codex 的原生权限行为。`[sandbox_workspace_write] network_access = true` 保留当前客户端支持的形式。

## 远程目录与本地文件

管理员应在这条 API Key 所属 OpenAI 分组的编辑页，在「固定账号获取模型列表」区域打开「保留上游隐藏的 Codex 自动模式」（`keep_hidden_auto_modes = true`），保存后重新打开分组核对。这个现有开关独立于「使用特定账号获取模型列表」，也适用于调度器取得的目录；本方案推荐显式打开，系统默认仍为关闭。它保留上游实际提供且已隐藏的 `codex-auto-*` 条目（如 `codex-auto-review`）及原始元数据，继续遵守账号 mapping 和分组 allowlist，不生成上游没有的模型，也不改变普通 `/v1/models` 列表。

默认远程模式导出同源 `model_catalog_url`，客户端使用 provider 的认证读取和刷新目录。URL 不固定 `client_version`，由 Codex 自己发送版本。目录中的未知字段随下载件保留。

选择本地文件后，点击「下载目录」，把 `codex-models.json` 保存到页面标出的路径。TOML 使用 `model_catalog_json = "~/.codex/codex-models.json"`，Windows 同样使用 `~/`。这里的 `~` 是运行 Codex 的当前用户的实际 home；单独设置 `CODEX_HOME` 不会改变这个文件的位置。Windows 对应 `%USERPROFILE%\.codex\codex-models.json`。本地目录在客户端启动时加载，更新文件后需重启 Codex。

完整目录超过 1 MiB 时，页面沿已有行为切换到本地文件模式。下载文件是模型元数据快照，不含 API Key；它不会自动跟随网关的目录缓存更新。

修改分组目录配置后，应重新获取目录；使用本地文件时重新下载并替换目录文件，再重启 Codex 读取。

普通 HTTP device 请求只有在客户端的 reviewer 角色元数据、会话引用和最终 `codex-auto-review` 模型一致时，才采用 Guardian reviewer 请求规则：发送 reviewer 标记、不发送 routing hint，并移除 `service_tier`，包括管理员强制的档位。用量仍按最终请求及实际响应计价，其他模型和管理限制保持。缺失或冲突的信息不会自动补全；原生父响应和 credits 字段只保留客户端实际提供的值。

## Access program

`cyber_access_programs = true` 声明自定义 provider 支持选择和转发 access program，不赋予账号资格，也不保证 CLI 缺省请求会自动选择 `standard`。Codex 0.177.4 的 API-key access program 功能默认开启，无需再添加 feature 开关。Daybreak 是否可用仍由上游账号资格和实际目录决定。

客户端读取的真实目录中，所选模型的 `available_access_programs.cyber` 包含 `standard` 时，可使用现有 CLI 参数显式选择：

```bash
codex exec --cyber-access-program standard "你的任务"
```

app-server 调用方若要显式选择 `standard`，需要在 `turn/start` 参数中传入 `cyberAccessProgram: "standard"`。省略该参数仍是合法缺省（`None`），与显式 `standard` 不同；网关保留这个区别，不替调用方补默认值。

## 选择 gpt-6.3-astra

先按上面的页面流程获取目录和完整配置，确认这条 API Key 实际取得的目录包含 `gpt-6.3-astra`。保留页面生成的 API Key 环境变量、自定义 `OpenAI` provider、普通 HTTP、目录来源和其他开关；随后在同一份 `config.toml` 最前面的顶层字段中，把以下三项改为：

```toml
model = "gpt-6.3-astra"
review_model = "gpt-6.3-astra"
model_reasoning_effort = "medium"
```

这三项需要替换页面已有的同名顶层项，不要重复追加到 provider 或 features 表内。页面仍按现有规则优先选择 `gpt-6.1-sol`，因此复制页面配置之后需要明确完成这一步。`medium` 是 Astra 的推荐默认强度；目录应同时保留该模型的完整元数据。

保存后从已经设置 `SUB2API_API_KEY` 的终端重新启动 Codex，再新建会话使用该默认值。已有会话不会因修改配置文件自动切换模型或推理强度；自定义 provider 下会话中的 `/model` 选择也不会把这些默认值持久写回用户配置。

已设置 `CODEX_HOME` 时，用户配置保存在 `$CODEX_HOME/config.toml`；本地目录模式中页面给出的 `~/.codex/codex-models.json` 仍相对实际用户 home 展开，与 `CODEX_HOME` 分别处理。使用远程目录模式时，保留页面给出的同源 `model_catalog_url` 及 `api_key_model_discovery`；使用本地模式时，保留实际下载的完整目录文件。

Astra 的原生 Persistent 模式在请求中发送 `reasoning.effort = "disabled"`，后续会话也可以通过 `configuration_update` 发送这个值。用量记录保留实际的 `disabled` 字符串，页面显示为 `Disabled`；它表示原生 Persistent 的 wire 值，与 `none` 不同。该值沿用现有默认的 1x 推理强度倍率，费用仍按实际 token、缓存、服务档位和其他既有计价规则计算；分组上限和可配置推理强度倍率的档位集合不因此增加。

## HTTP 视频工具输入

普通 HTTP Responses 保留 `video_metadata_call`、`video_metadata_call_output`、`video_read_call`、`video_read_call_output` 的原 `id`、`call_id` 及同次 `input` 中可识别的引用关系，不把视频项改写为普通 function 项。普通孤立 function output 的既有校验和清理规则保持。

固定 Codex 0.177.4 未提供这条视频输入与工具回执链。真实 OAuth 账号的视频资格与完整三轮上游交互仍未验证；这项网关字段修订不改变客户端能力，也不表示 Astra 或上游不支持视频。

## 其他配置入口

「兼容模式」和「Codex CLI (WebSocket)」保留各自现有配置，需按所选模式单独使用。「导入到 CCS」是另一条供应商配置流程：链接携带该 API Key，由 CC Switch 管理供应商，保留 CC Switch 的已有全局设置，目录由 CC Switch 或客户端另行决定。它不会继承本页的完整推荐配置、模型目录选择或终端环境变量设置。

## 明确拒绝与用量记录

普通 OpenAI HTTP 文本请求遇到以下明确拒绝时，只有本次上游响应在该协议支持的位置实际报告了 `usage` 对象，才沿原有价格和计费方式记账：`invalid_prompt`、`misalignment_policy_violation`、`content_policy_violation`、`cyber_policy`、`bio_policy`、`inference_hook_denied`、`invalid_access_program`、`unsupported_access_program`、`budget_reached`、`access_program_not_enabled`。

同次响应较早流帧中的 `usage` 对象也算。显式零、空对象 `{}` 或只有未知字段的对象仍有记账资格，按次定价时可能产生费用；全程缺失 `usage`、值为 `null` 或非对象时，不生成用量记录，也不扣费。错误仍按原协议返回。WebSocket 和其他错误继续沿用原有规则。

流式图片在失败时不会首次交付仍暂存的完整图片。已经下发的图片、非流式响应和成功 EOF 收尾继续沿用原有规则。

## 网关版本与升级

管理员应在系统设置中显式保存出站 Codex 版本 `0.177.4`（`openai_codex_client_version`）、关闭自动同步（`openai_codex_version_auto_sync_enabled = false`）、最低版本 `0.177.4`（`min_codex_version`），最高版本留空（`max_codex_version`）。清空旧的自定义 Codex User-Agent 后缀（`openai_codex_user_agent`），使用规范出站身份；手动版本优先于历史自动同步值。已有数据库中的显式设置需要实际更新，更换镜像不会自动改写旧设置。保存后重新打开设置页核对这些值，并检查目录版本和出站 User-Agent 的版本均为 `0.177.4`。原生 device 的普通 Responses（含同端点的原生压缩）及独立搜索请求使用统一出站身份的 `Version: 0.177.4`，不采用下游自报版本；独立搜索使用 `Accept: */*`。其他端点沿各自的请求头规则。

本节仅覆盖单向升级。升级前备份数据库和配置，并核对所用版本的升级说明、镜像摘要及归档 SHA256。沿用原数据库、账号行、API Key、JWT 配置和设备 seed，由应用执行官方数据库迁移，不手工改持久格式。

供本推荐路径使用的 OpenAI OAuth 账号启用「仅官方客户端」（`codex_cli_only`）。需要使用真实 app-server 时，可通过现有全局 `codex_cli_only_allow_app_server_clients` 或该账号的 `codex_cli_only_allow_app_server` 开关放行；任一开关允许即可。关闭「仅官方客户端」只跳过客户端家族检查，独立最低版本检查仍按其适用范围执行。

为这些 API Key 配置的分组还应在「OpenAI Live」中关闭「允许访问 Live」（`allow_live = false`），保存后重新打开分组核对。该分组开关控制独立的 Live 语音入口；客户端 provider 的 `supports_websockets = false` 只控制 Codex 的连接方式，不能代替分组设置。更换镜像不会自动关闭已有分组的 Live 权限。

## 更新账号认证

日常在管理页面使用“刷新令牌”续期，或使用“重新授权”提交本次授权结果。普通配置编辑会保留保存时账号的最新认证，避免旧表单覆盖期间已经轮换的令牌。重新授权只有在本次材料能够独立确认同一用户、所选 workspace 和认证方式时，才继承省略的旧认证字段；不能确认时使用本次新授权材料，并保留账号的本地配置。

直接调用 `PUT /api/v1/admin/accounts/:id` 或 `POST /api/v1/admin/accounts/bulk-update` 替换认证时，如果请求仍要借用旧 refresh token、ID token 或有效身份材料，本次输入必须能独立确认与旧授权相同的用户、所选 workspace 和认证方式。否则接口明确拒绝，原记录不改。管理员登录会话和全权管理密钥的通用 Bulk 中，任一目标不满足条件时，整批凭据与这次一并提交的账号字段都不写入；修正输入后再提交整批。受限管理密钥的 Bulk 仍逐账号提交和返回结果，每行分别执行同一拒绝规则，成功行不因其他行失败而撤销。只改备注或配置、认证值实际未变的请求不因此被拒绝。

这项规则覆盖实际持有 bearer 的 OpenAI OAuth 账号，包括普通 OAuth、PAT，以及 device 和非 device 模式；device 子账号可能使用非 device 父账号的认证，因此不能只按被编辑行的指纹模式判断。纯 AgentIdentity、没有独立凭据的 Spark 子账号和其他平台不适用这条普通接口规则。页面刷新令牌、专用重新授权和 CRS 仍使用各自的处理路径。

Codex session 导入更新已有账号也遵守部分换据校验：新 token 需要继承旧认证时，本次材料须独立确认同一用户、workspace 和认证方式；不足时该条明确失败。相同 access token 的 accessToken-only 重导仍可保留旧认证，确认同 owner 的轮换会继承保存时最新 refresh token。新建和原账号匹配规则保持；缺少材料时可使用页面重新授权。

手工轮换应提交本次授权取得的资料，不要复制原账号的用户或 workspace 字段来填充缺失信息。同一用户、workspace 和认证方式被本次输入独立确认后，可以省略 refresh token，保存时会保留锁内最新值。独立的新授权不强制要求已知用户或 workspace；若不需要继承旧认证材料，即使这些身份未知也可以保存。

省略字段仍沿各入口原有规则处理：管理员会话或全权密钥的默认 PUT 提供非空 `credentials` 对象时，只保留省略的敏感键，其他凭据键以本次输入为准；通用 Bulk 和受限编辑按补丁合并，保留省略的键。需要清除旧认证材料时，应按接口字段明确提交空值，或使用页面重新授权，不能用省略敏感键来表示清除。

认证替换本身不会额外清除同行已有的用量窗口、点数／重置卡展示快照和自动兑换状态；默认管理接口的显式 `extra` 编辑仍沿原规则处理。这些观察不用于证明新授权的用户身份。

普通 device OAuth 账号的管理用量刷新复用额度查询，会读取额度和重置卡详情，必要时先刷新凭据；凭据准备完成后，额度和卡详情共用 20 秒上游调用预算。查询失败或没有额度窗口时保留原观察并显示刷新失败。账号测试和 compact 测试仍有各自的上游请求，停用或迁移账号时也应暂停主动用量读取。

## 人工迁移单个账号并保留设备身份

兼容本方案设备身份派生规则的实例之间，可以把单个 OpenAI OAuth device 账号从 A 迁往 B，再从 B 迁往 C。账号导出文件已经包含完整凭据和 `codex_fingerprint_seed`。目标导入时选择“迁移并保留设备身份”，在第一次创建账号时同时保存原 seed 和凭据，沿相同规则得到相同的 `installation_id`。普通导入仍生成新设备身份；普通创建、PUT／Bulk 不因此获得覆盖 seed 的能力。CRS 同步也不能通过远端 extra 指定或替换本地 seed；新建在所选模式需要身份时本地生成，已有账号保留其有效 seed，只有需要身份而本地值无效或缺失时才生成。历史有效值不会被批量更换。

按以下顺序人工交接：

1. 事先准备目标的兼容版本、device 普通 HTTP 配置和代理。按已有导出流程包含代理及其 `proxy_key` 关联；目标只会按实际关联复用或导入代理，不会仅凭代理名称自动绑定。导出不包含账号状态、是否调度、分组或定时测试计划，目标账号沿现有导入规则创建为 active、可调度，页面默认不绑定分组。这些配置需要单独准备。
2. 在源端关闭该账号的调度并停止新业务，等待已经开始的业务及其收尾结束。如果存在共享其凭据的 Spark 子账号，也停止这些子账号的新业务。母账号关闭调度不替代子账号的停止操作。
3. 将源账号设为 inactive，暂停源账号及相关子账号的定时测试，并回读保存结果。停止继续对源账号发起刷新、测试、重新授权、CRS、主动用量或其他管理请求。如果已配置相关插件、脚本或 v1 渠道配额监控，也暂停这些来源。等待时使用已有结果、无上游副作用的账号／计划查询及日志，避免账号页面的主动用量探针又发起请求。
4. 确认已经开始的 refresh、测试及后续工作完成，最新凭据已保存。已知后台刷新可结合账号完成日志及对应周期完成日志，显式刷新可核操作结束和数据库凭据读回；测试还需核结果与计划的最后运行记录。单凭业务并发为零、refresh 锁释放、固定等待时间或凭据暂时没变，不能确认这些工作已结束。inactive 会阻止尚未通过锁内检查的普通刷新，但已经通过检查的请求仍可完成，强制管理刷新也有自己的入口。
5. 完成以上确认后，按源账号 ID 重新导出。源端继续保持停用，在目标的账号导入页开启“迁移并保留设备身份”，导入并验证实际账号、代理和出站身份。导出不包含 Spark 子账号及父子关系；需要保留其用途时，应先记下分组和独立调度配置，在目标按需重建并验证。删除源母账号会先删除其子账号。目标验证完成后再人工删除源账号。程序不会协调两个实例、同步凭据或代为删除源账号。
6. 后续 B→C 必须在 B 完成同样的停用、等待和保存流程后重新导出。B 的 refresh 可能已轮换凭据，不能重用 A 的旧文件。

现有管理能力没有按单个账号列出并等待所有后台工作的统一接口。人工交接须掌握该账号的实际调用来源；若有无法确认的旧任务、已发出的 refresh 结果未知或凭据保存错误，应先解决这些问题再导出。正常停止／重启可以结束旧进程中的辅助任务，但进程退出或 `/health` 恢复不能证明一次未知的令牌轮换已保存，不替代上述确认。

接口使用原 `POST /api/v1/admin/accounts/data`，在请求顶层设置 `preserve_device_identity: true`；省略或 false 仍为普通导入。迁移选项作用于本次全部账号，结果沿原有逐项成功／失败显示。不合格账号不会降级为普通导入；同批相同身份只会创建一次，后续项报告冲突，并发迁移请求也不能同时创建同一身份。已存在的未删除 OAuth-like 账号仍持有相同 seed 时，即使 inactive 或暂时关闭指纹收敛，也会冲突；session/full 实际使用了相同 installation 时同样冲突。不会自动合并或覆盖。此冲突检查只属于迁移导入；CRS 使用上述本地 seed 规则。

迁移接受 OpenAI、OAuth、device 账号的现有认证材料，包括持自身 access token 的 PAT；独立 AgentIdentity 签名认证、setup-token 和其他模式不适用。普通 OAuth 至少须有非空字符串 access token 或 refresh token，PAT 须有 access token。ID token、已知 owner 和可解码 JWT 不是新增必填条件。仅有 refresh token 的账号可以按原值迁入，但业务请求仍受既有刷新触发条件约束；需要时使用现有管理“刷新令牌”取得 access token。PAT 不会因此新增 refresh 流程。

迁移保留源凭据中的已存认证字段，不从 ID token 重新补 owner，也不借目标已有账号的旧认证。缺失或非法 seed 明确失败，不随机补种。进程内 cookie、连接和续轮来源记录不迁移；会话 ID 和原生引用继续由各客户端保留。目标会移除没有本地来源记录的 `x-codex-turn-state` 请求头，其他原生引用和密文继续按既有规则处理；密文被上游明确拒绝时仍可能触发既有有限清理并损失相应历史内容。相同 installation 不表示会话已无缝恢复。

## 插件取得 device PAT 身份

插件主动取得 device PAT 身份时，返回的 bearer、身份头和代理来自同一凭据快照；已经观察到来源变化时会返回错误。PAT 不会自动 refresh，此路径也不自动重试业务请求。

## 计划停机与重启

计划停机前，先完成正在进行的管理备份和恢复，再停止接收新业务和管理请求。正常收到 `SIGTERM` 后，应用用一个总计200秒的 `Server.Shutdown` 预算等待所有 HTTP handler，随后按原顺序执行 `Cleanup`；空闲时会立即结束等待。200秒从本次收到停止信号开始计算，不是每条请求各有200秒。管理并发槽归零不足以确认晚到的用量已经记账，应用退出前应保持 PostgreSQL 和 Redis 可用。

仓库提供的四份 Compose 模板都为 `sub2api` 设置 `stop_grace_period: 230s`。修改现有部署文件后需要重建应用容器才能更新其停止设置；仅 `restart` 不会应用 Compose 配置变化。正式停止和重启命令也显式使用230秒，避免现有容器的较短默认值截断应用等待：

```bash
docker compose stop --timeout 230 sub2api
docker compose restart --timeout 230 sub2api
```

直接运行 Docker 时创建应用容器应带 `--stop-timeout 230`；现有容器使用 `docker stop --timeout 230 sub2api` 或 `docker restart --timeout 230 sub2api`。systemd 的所附模板和新安装生成单元设置 `TimeoutStopSec=230s`；已有自定义单元需要先用 `sudo systemctl edit sub2api` 添加 `[Service]` 下的 `TimeoutStopSec=230s`，执行 `sudo systemctl daemon-reload`，再通过 `systemctl show sub2api -p TimeoutStopUSec` 核对。Apple container 脚本为应用停止设置230秒，PostgreSQL/Redis 保留原30秒。

230秒不是全部 `Cleanup` 的完成保证。仍在执行的备份/恢复停止逻辑可能超过此宽限，因此必须在维护前先完成；从 `SIGTERM` 起仍需超过200秒的业务（例如尚有315秒等待的请求）也可能被截断。

Linux 正常运行态的管理“重启”也向自身发送 `SIGTERM`，进入同一应用等待与清理流程；初次安装 setup 的重启仍沿原有退出流程。内部自发信号不会启动 Docker 的230秒强制停止计时。管理页组件发起一次重启操作，不因健康探测失败或超时重发；保留初始8秒等待后检查 `/health`，在点击起总计230秒的浏览器等待预算内仅在健康检查成功时自动刷新，单次健康请求最多等5秒。明确的 HTTP 拒绝会直接显示原错误，不把原进程健康当作重启成功；等待超时则保留页面、提示手动检查和刷新。既有鉴权401刷新后的请求重放规则不变。此浏览器预算不替代容器停止宽限或备份/恢复前置条件。

进程退出后的自动拉起依赖已有监督：所附 Compose 的 `restart: unless-stopped`、systemd 的 `Restart=always` 或 Apple container 脚本的 supervisor。直接 `docker run` 使用完整管理功能时应同时设置 `--restart unless-stopped`；没有重启策略的容器收到内部信号后只会退出，页面不能替它启动容器。

## 自动兑换的管理状态

管理页的“自动兑换已登记”对应已有 `resetting` 状态。系统在发送兑换请求前保存该状态；如果随后关闭触发窗口，本次请求可能没有发出，该状态仍保留已登记的尝试事实。它不作取消、已扣卡或兑换成功的判定。已经记录的成功或失败结果可在自动兑换审计日志中核对。


## Spark 影子账号的代理还原

影子账号的代理由母账号管理。影子行不提供独立“切回原代理”按钮，直接调用该接口也会拒绝并提示在母账号操作。母账号还原后，沿现有传播同步影子的代理和回退来源标记；子行不再把旧回退来源显示为可操作的还原状态。之后代理再次到期，仍沿现有自动改投规则记录本次首次来源。
