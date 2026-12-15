# Codex 0.177.4 普通 HTTP 推荐配置

## 网关版本与升级

管理员应在系统设置中显式保存出站 Codex 版本 `0.177.4`（`openai_codex_client_version`）、关闭自动同步（`openai_codex_version_auto_sync_enabled = false`）、最低版本 `0.177.4`（`min_codex_version`），最高版本留空（`max_codex_version`）。清空旧的自定义 Codex User-Agent 后缀（`openai_codex_user_agent`），使用规范出站身份；手动版本优先于历史自动同步值。已有数据库中的显式设置需要实际更新，更换镜像不会自动改写旧设置。保存后重新打开设置页核对这些值，并检查模型目录请求和业务请求的出站版本均为 `0.177.4`。

本节仅覆盖单向升级。升级前备份数据库和配置，并核对所用版本的升级说明、镜像摘要及归档 SHA256。沿用原数据库、账号行、API Key、JWT 配置和设备 seed，由应用执行官方数据库迁移，不手工改持久格式。

供本推荐路径使用的 OpenAI OAuth 账号启用「仅官方客户端」（`codex_cli_only`）。需要使用真实 app-server 时，可通过现有全局 `codex_cli_only_allow_app_server_clients` 或该账号的 `codex_cli_only_allow_app_server` 开关放行；任一开关允许即可。关闭「仅官方客户端」只跳过客户端家族检查，独立最低版本检查仍按其适用范围执行。
