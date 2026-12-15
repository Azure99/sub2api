# Codex 0.177.4 普通 HTTP 推荐配置

Astra 的原生 Persistent 模式在请求中发送 `reasoning.effort = "disabled"`，后续会话也可以通过 `configuration_update` 发送这个值。用量记录保留实际的 `disabled` 字符串，页面显示为 `Disabled`；它表示原生 Persistent 的 wire 值，与 `none` 不同。该值沿用现有默认的 1x 推理强度倍率，费用仍按实际 token、缓存、服务档位和其他既有计价规则计算；分组上限和可配置推理强度倍率的档位集合不因此增加。

## HTTP 视频工具输入

普通 HTTP Responses 保留 `video_metadata_call`、`video_metadata_call_output`、`video_read_call`、`video_read_call_output` 的原 `id`、`call_id` 及同次 `input` 中可识别的引用关系，不把视频项改写为普通 function 项。普通孤立 function output 的既有校验和清理规则保持。

固定 Codex 0.177.4 未提供这条视频输入与工具回执链。真实 OAuth 账号的视频资格与完整三轮上游交互仍未验证；这项网关字段修订不改变客户端能力，也不表示 Astra 或上游不支持视频。

## 网关版本与升级

管理员应在系统设置中显式保存出站 Codex 版本 `0.177.4`（`openai_codex_client_version`）、关闭自动同步（`openai_codex_version_auto_sync_enabled = false`）、最低版本 `0.177.4`（`min_codex_version`），最高版本留空（`max_codex_version`）。清空旧的自定义 Codex User-Agent 后缀（`openai_codex_user_agent`），使用规范出站身份；手动版本优先于历史自动同步值。已有数据库中的显式设置需要实际更新，更换镜像不会自动改写旧设置。保存后重新打开设置页核对这些值，并检查目录版本和出站 User-Agent 的版本均为 `0.177.4`。原生 device 的普通 Responses（含同端点的原生压缩）及独立搜索请求使用统一出站身份的 `Version: 0.177.4`，不采用下游自报版本；独立搜索使用 `Accept: */*`。其他端点沿各自的请求头规则。

普通 HTTP device 请求只有在客户端的 reviewer 角色元数据、会话引用和最终 `codex-auto-review` 模型一致时，才采用 Guardian reviewer 请求规则：发送 reviewer 标记、不发送 routing hint，并移除 `service_tier`，包括管理员强制的档位。用量仍按最终请求及实际响应计价，其他模型和管理限制保持。缺失或冲突的信息不会自动补全；原生父响应和 credits 字段只保留客户端实际提供的值。

本节仅覆盖单向升级。升级前备份数据库和配置，并核对所用版本的升级说明、镜像摘要及归档 SHA256。沿用原数据库、账号行、API Key、JWT 配置和设备 seed，由应用执行官方数据库迁移，不手工改持久格式。

供本推荐路径使用的 OpenAI OAuth 账号启用「仅官方客户端」（`codex_cli_only`）。需要使用真实 app-server 时，可通过现有全局 `codex_cli_only_allow_app_server_clients` 或该账号的 `codex_cli_only_allow_app_server` 开关放行；任一开关允许即可。关闭「仅官方客户端」只跳过客户端家族检查，独立最低版本检查仍按其适用范围执行。

## 更新账号认证

日常在管理页面使用“刷新令牌”续期，或使用“重新授权”提交本次授权结果。普通配置编辑会保留保存时账号的最新认证，避免旧表单覆盖期间已经轮换的令牌。重新授权只有在本次材料能够独立确认同一用户、所选 workspace 和认证方式时，才继承省略的旧认证字段；不能确认时使用本次新授权材料，并保留账号的本地配置。

直接调用 `PUT /api/v1/admin/accounts/:id` 或 `POST /api/v1/admin/accounts/bulk-update` 替换认证时，如果请求仍要借用旧 refresh token、ID token 或有效身份材料，本次输入必须能独立确认与旧授权相同的用户、所选 workspace 和认证方式。否则接口明确拒绝，原记录不改。管理员登录会话和全权管理密钥的通用 Bulk 中，任一目标不满足条件时，整批凭据与这次一并提交的账号字段都不写入；修正输入后再提交整批。受限管理密钥的 Bulk 仍逐账号提交和返回结果，每行分别执行同一拒绝规则，成功行不因其他行失败而撤销。只改备注或配置、认证值实际未变的请求不因此被拒绝。

这项规则覆盖实际持有 bearer 的 OpenAI OAuth 账号，包括普通 OAuth、PAT，以及 device 和非 device 模式；device 子账号可能使用非 device 父账号的认证，因此不能只按被编辑行的指纹模式判断。纯 AgentIdentity、没有独立凭据的 Spark 子账号和其他平台不适用这条普通接口规则。页面刷新令牌、专用重新授权和 CRS 仍使用各自的处理路径。

Codex session 导入更新已有账号也遵守部分换据校验：新 token 需要继承旧认证时，本次材料须独立确认同一用户、workspace 和认证方式；不足时该条明确失败。相同 access token 的 accessToken-only 重导仍可保留旧认证，确认同 owner 的轮换会继承保存时最新 refresh token。新建和原账号匹配规则保持；缺少材料时可使用页面重新授权。

手工轮换应提交本次授权取得的资料，不要复制原账号的用户或 workspace 字段来填充缺失信息。同一用户、workspace 和认证方式被本次输入独立确认后，可以省略 refresh token，保存时会保留锁内最新值。独立的新授权不强制要求已知用户或 workspace；若不需要继承旧认证材料，即使这些身份未知也可以保存。

省略字段仍沿各入口原有规则处理：管理员会话或全权密钥的默认 PUT 提供非空 `credentials` 对象时，只保留省略的敏感键，其他凭据键以本次输入为准；通用 Bulk 和受限编辑按补丁合并，保留省略的键。需要清除旧认证材料时，应按接口字段明确提交空值，或使用页面重新授权，不能用省略敏感键来表示清除。

认证替换本身不会额外清除同行已有的用量窗口、点数／重置卡展示快照和自动兑换状态；默认管理接口的显式 `extra` 编辑仍沿原规则处理。这些观察不用于证明新授权的用户身份。

CRS 同步也不能通过远端 extra 指定或替换本地 seed；新建在所选模式需要身份时本地生成，已有账号保留其有效 seed，只有需要身份而本地值无效或缺失时才生成。历史有效值不会被批量更换。

## Spark 影子账号的代理还原

影子账号的代理由母账号管理。影子行不提供独立“切回原代理”按钮，直接调用该接口也会拒绝并提示在母账号操作。母账号还原后，沿现有传播同步影子的代理和回退来源标记；子行不再把旧回退来源显示为可操作的还原状态。之后代理再次到期，仍沿现有自动改投规则记录本次首次来源。
