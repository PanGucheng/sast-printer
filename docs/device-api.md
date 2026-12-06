# 打印机终端接入

## 启用与授权

一块 STM32 屏幕通过 ESP32 访问授权打印机。把 `config.example.yaml` 中的 `device_api` 配置复制到部署配置。填入稳定的 `device_id`、密钥的十六进制 SHA-256 摘要，以及至少一条已存在的 `printers[].id` 和显示名。各条配置应指向不同的 CUPS 队列。第一条是开机默认选项。填入飞书运维群的 `report_chat_id` 并启用现有 Bot 后，报障才会通知该群。

为终端生成随机密钥。例如使用 `openssl rand -hex 32`，对输出文本本身计算 SHA-256 时省略行尾。ESP32 保存原始密钥，通过 HTTPS 请求头 `X-Printer-Device-Key` 发送。GoPrint 保存摘要。旧网页继续使用 `goprint_session` Cookie，旧手动双面链接继续使用原有令牌。设备接口关闭时返回 404，密钥错误返回 401，对授权范围外的打印机访问返回 403。

已鉴权请求按终端独立限流，每秒 20 次。鉴权失败的请求与网页请求共用来源 IP 限额。触发限流时返回 429，并通过 `Retry-After` 返回等待秒数。

## HTTP 交互

以下路径均以 `/api/device/v1` 开头，完整字段见 [OpenAPI](../openapi.yaml)。

| 接口 | 终端用途 |
| --- | --- |
| `GET /printers` | 列表按配置顺序返回，开机选择 `default_printer_id` |
| `GET /printers/{id}/snapshot` | 按当前打印机查询 IPP 状态、接单能力、原因和队列首页 |
| `GET /printers/{id}/queue?after_id=20` | 从游标之后读取一页活跃任务，按 CUPS 数字任务 ID 升序，每页最多 20 项 |
| `POST /printers/{id}/reports` | 传入 `category` 和可选 `comment`，持久化后返回报告编号、打印机状态摘要和通知结果 |
| `GET /printers/{id}/reports/{report_id}` | 用编号读取该终端在该打印机上的报告及通知状态 |

队列取自 CUPS 的活跃任务，显示 CUPS 报告的任务名，省略提交者字段。同一 CUPS 队列的直接送印任务也会列出。`active_count` 是整条活跃队列的任务数，`current_job` 优先选正在处理的任务，其次选处理中暂停的任务。同一状态按最小任务 ID 选取，与当前页无关。任务的 `impressions` 和 `impressions_completed` 是 CUPS 回报的印面计数，缺失时为 `null`。印面与纸张不同，这两项也可能按不同方式计入份数，因此终端不据此推算百分比。游标 `next_after_id` 为空时已到末页。快照状态与队列各有 `available`。队列查询失败时返回 503，`available: false`，总数为 `null`。接单属性缺失时为 `null`。

界面把请求、数据和结果按打印机 ID 关联。切到 B 时读取 B 的快照和队列，A 的迟到响应仍归入 A。故障确认框在打开时记录目标打印机，提交、重试和结果提示沿用该目标。

报障写入请求必须带 `Idempotency-Key`。同一用户操作的网络重试复用原路径、参数和键，新操作生成新键。重复提交已完成的操作会复用原结果，同一键用于不同请求会返回 409。若提交结果不明，先用原键重试，取得报告编号后可通过 GET 查询报告。报障尚未持久化时，存储故障恢复后可复用原键。并发重复提交可能返回 409 `operation_in_progress_or_unknown`，稍后用原键重试。

报告类型为 `general`、`paper_jam`、`paper_out`、`consumable`、`print_quality`、`connection`、`other`，可选备注最多 240 字符。`sent` 为飞书确认接收，`failed` 为发送失败，`unknown` 为发送结果不明，`not_configured` 为运维群或 Bot 未配置。GET 可在通知期间返回 `sending`，用 GET 查询最终状态。飞书失败时报告仍可按编号查阅。

## 恢复与发布

以一个 GoPrint 实例独占 `goprint-state` 卷运行。报告和幂等记录存于 `/var/lib/goprint/device-api`。飞书发送结果不明时保留报告，重启后首次读取时以 `unknown` 标记，避免向群里重复发送同一故障。后台每小时按文件最近更新时间清理超过 30 天的操作记录与超过 90 天的报告。报告仍在保留期内时，复用原报障键可找回报告。服务启动无需读取历史报告，损坏记录仅影响对应查询。

发布前在两台实机检查切换、直接通过 CUPS 提交的任务、CUPS 暂时离线、断线重试、服务重启，以及飞书通知的失败和正常送达。验证后启用 `device_api.enabled`，应急时可关闭设备入口并保留持久卷。
