package scan

// Descriptions and argument schemas of the scan tools.
//
// Generated from native/contract/data/tools.json of WMPFWorkbench-go; the names,
// descriptions and schemas are the contract's, verbatim. Regenerate rather than edit.
const (
	rulesDesc    = "敏感扫描规则管理；action 必填（默认 list）：list 列出；add 需 pattern（name/severity 可选），返回 rule.id；update/remove 用 id 或 name 定位（二选一，建议用 add 返回的 id），update 可改 name/pattern/severity/enabled；失败 ok=false + reason。"
	rulesSchema  = "{\"type\":\"object\",\"properties\":{\"action\":{\"type\":\"string\",\"description\":\"操作类型\",\"default\":\"list\",\"enum\":[\"list\",\"add\",\"update\",\"remove\"],\"title\":\"动作\"},\"name\":{\"type\":\"string\",\"description\":\"规则名称（add 时必填；update/remove 时与 id 二选一用于定位）\",\"default\":\"\",\"title\":\"名称\"},\"pattern\":{\"type\":\"string\",\"description\":\"正则表达式（仅 add/update 使用）\",\"default\":\"\",\"title\":\"正则\"},\"severity\":{\"type\":\"string\",\"description\":\"严重度（仅 add/update 使用，默认 info）\",\"default\":\"info\",\"title\":\"严重度\"},\"id\":{\"type\":\"string\",\"description\":\"规则 id（add 返回；与 name 二选一）\",\"default\":\"\",\"title\":\"标识\"},\"enabled\":{\"type\":\"boolean\",\"default\":true,\"title\":\"是否启用\",\"description\":\"是否启用（仅 update 使用）\"}}}"
	runDesc      = "扫描当前打开小程序的已还原源码；path 可省略，默认使用当前目标。若源码尚未还原，会先自动提交解密任务并返回 action=decrypt_started，完成后再扫描。"
	runSchema    = "{\"type\":\"object\",\"properties\":{\"path\":{\"type\":\"string\",\"description\":\"路径\",\"title\":\"路径\"},\"session_id\":{\"title\":\"会话 ID\",\"type\":\"string\",\"description\":\"可选：指定多小程序并发调试下的目标会话 ID；省略时使用当前活动会话\"}}}"
	reportDesc   = "返回最近生成的 HTML 扫描报告路径。"
	reportSchema = "{\"type\":\"object\",\"properties\":{}}"
)
