# ARTEX DevTools（Manifest V3）

用于人机协同测试的轻量 Chrome / Edge DevTools 面板：操作员在自己日常浏览器中手工浏览或登录复杂业务站点时，无需配置 MITM 代理或信任证书，可直接挑选单条 HTTP 请求一键同步到 ARTEX 任务，或指派高优探索意图。

## 安装与使用

1. 打开 Chrome 扩展管理页（`chrome://extensions`），开启**开发者模式**，点击**加载已解压的扩展程序**，选择本目录（目录内应直接包含 `manifest.json`）；Edge 可在对应扩展页加载。
2. 打开目标站点的 DevTools 并切换到 **ARTEX** 面板，随后刷新页面开始采集请求。
3. 填写 ARTEX 后端地址与管理员密码（默认 `http://127.0.0.1:8787`；远程地址须使用 HTTPS，不支持带路径前缀的部署地址）。
4. 点击**连接**并授予目标后端的访问权限，选择目标任务与一条请求，核对预览内容。
5. 点击**同步资产与流量**保存请求；或点击**指派高优意图**，在导入请求的同时创建 `priority=10` 意图并唤醒/恢复任务（后者需在 ARTEX 启用流量录制，确保 worker 可调用 `traffic_get`）。

## 认证与权限

- 复用 `POST /api/auth/login`（`username=ARTEX`），密码在登录请求发出后立即清空，JWT 仅保存在 `chrome.storage.session`，退出时清除。
- 不注入任何网页内容脚本，不向被测站点发送令牌，仅通过 [Chrome permissions API](https://developer.chrome.com/docs/extensions/reference/api/permissions) 按需申请指定 ARTEX 后端 origin 的访问权限。

## 采集与导入边界

- **采集范围**：基于 [DevTools Network API](https://developer.chrome.com/docs/extensions/reference/api/devtools/network)（非通用抓包代理），仅记录面板打开后完成的 HTTP/HTTPS 请求。服务工作进程重启导致连接断开时会提示重新打开面板，不会静默继续采集。
- **容量限制**：每个面板最多保留 200 条请求、4 MiB 内存；最多 20 个并发面板、32 个待读取响应正文回调。关闭面板即清除内存缓存，清空后旧回调不会回填。
- **凭据脱敏**：默认剥离 `Cookie`、`Set-Cookie`、`Authorization`、`Proxy-Authorization`、`X-API-Key`、`API-Key`；确需测试登录态时可显式勾选**包含身份头**。URL 参数与正文按预览原样上传，提交前请先核对预览。
- **规范化与正文限制**：移除 HTTP/2 伪首部并以规范化 HTTP/1.1 形式入库；DevTools 返回的正文通常已解码，非原始 wire bytes，不保证逐字节重放。请求与响应正文各上限 512 KiB；缺失请求体拒绝导入，二进制、不可用或超限响应体会被省略并标注说明（不作为真实空响应证据）。
- **幂等保护**：导入操作不会自动重放请求；后端基于内容哈希与图谱幂等校验，重复导入同一请求不会生成重复意图或探索任务。
