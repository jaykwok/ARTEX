# ARTEX 工具配方（v1）

ARTEX 支持通过声明式 YAML 将本机命令行工具以安全、严格受控的参数表暴露给 Agent，无需改动 Go 代码即可扩展能力。

## 加载规则

- 启动或装配会话时扫描 `config.json` 中 `runtime.recipe_dir`（默认可执行文件同级 `tools/`）下的 `*.yaml` 文件。
- 单文件上限 **128 KiB**，且仅允许包含单个 YAML 文档；存在未知字段、重复名称或缺失可执行程序时自动跳过并记日志。
- 修改配方文件后，**新会话**自动加载最新定义。
- 配方最终以 `recipe__<name>` 名称注册，默认分配给 `worker` / `retester`，可通过 `agents` 显式指定适用角色。
- 内置配方 `http_headers` 依赖 `curl`，`tls_certificate` 依赖 `openssl`；缺少其中任意一个不会阻止 ARTEX 启动。

## 示例

```yaml
version: 1
name: http_headers
enabled: true
command: curl
args: ["--head", "--max-time", "30", "--proto", "=http,https"]
short_description: 读取一个 HTTP 端点的响应头。
description: 请求只发送一次，不自动跟随重定向。
agents: [worker, retester]
parameters:
  - name: url
    type: string
    flag: --url
    required: true
    description: 完整 HTTP/HTTPS URL
```

## 参数与执行约束

- **严格 argv 格式**：不支持模板插值、shell 拼接或自由追加参数；固定子命令请写在 `args` 中，不允许由模型动态选择可执行程序。
- **参数类型与校验**：支持 `string` / `integer` / `boolean`，拒绝未知参数；`integer` 支持 `minimum` / `maximum`，非布尔参数支持字符串 `enum`。
- **传递方式**：每个参数必须在 `flag` 与 `position` 中二选一且仅设其一。
  - `flag` 默认拆分为两个 argv 元素；设置 `combined: true` 时合并为单个 `--flag=value`；`boolean` 参数为 `true` 时附加 flag、`false` 时省略。
  - `position` 按 `0` 起排序并排在全部 flag 参数之后，且不允许值以 `-` 开头（防止参数注入）。
- **延迟加载**：`short_description` 最多 200 字符；初始工具目录仅展示名称与短描述，模型按需通过 `tool_search` 加载完整 schema。
- **运行时限与输出**：由 `config.json` 的 `runtime` 段统一控制——默认前台等待 `120s` 后转后台，总时限 `1800s`，`no_output_seconds` 默认 `0`（关闭无输出超时）；完整输出落盘在本次运行目录，模型仅接收有界预览。自定义配方建议先在隔离测试目录验证。
