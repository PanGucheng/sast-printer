# 双打印机终端接入

## 启用与授权

一块 STM32 屏幕通过 ESP32 访问两台打印机。把 `config.example.yaml` 中的 `device_api` 配置复制到部署配置。填入稳定的 `device_id`、密钥的十六进制 SHA-256 摘要，以及两条已存在的 `printers[].id` 和显示名。两条配置应指向不同的物理打印机。第一条是开机默认选项。填入飞书运维群的 `report_chat_id` 并启用现有 Bot 后，报障才会通知该群。

为终端生成随机密钥。例如使用 `openssl rand -hex 32`，对输出文本本身计算 SHA-256 时省略行尾。ESP32 保存原始密钥，通过 HTTPS 请求头 `X-Printer-Device-Key` 发送。GoPrint 保存摘要。旧网页继续使用 `goprint_session` Cookie，旧手动双面链接继续使用原有令牌。设备接口关闭时返回 404，密钥错误返回 401，对授权范围外的打印机访问返回 403。

## HTTP 交互

以下路径均以 `/api/device/v1` 开头，完整字段见 [OpenAPI](../openapi.yaml)。

| 接口 | 终端用途 |
| --- | --- |
| `GET /printers` | 列表按配置顺序返回。开机选择 `default_printer_id`，后台用这条接口更新两台的待翻面提示 |
| `GET /printers/{id}/snapshot` | 按当前打印机查询 IPP 状态、接单能力、原因、队列首页和待翻面任务 |
| `GET /printers/{id}/queue?after_id=20` | 从游标之后读取一页活跃任务，按 CUPS 数字任务 ID 升序，每页最多 20 项 |
| `POST /printers/{id}/duplex/{job_id}/actions/{action}` | 空请求体，`action` 可为 `continue`、`extend` 或 `cancel` |
| `POST /printers/{id}/reports` | 传入 `category` 和可选 `comment`，持久化后返回报告编号、打印机状态摘要和通知结果 |
| `GET /printers/{id}/reports/{report_id}` | 用编号读取该终端在该打印机上的报告及通知状态 |

队列取自 CUPS 的活跃任务，保留送印文件名并省略提交者字段。游标是 `next_after_id`，为空表示已经到末页。CUPS 队列实时变动，重新打开列表时从头取。快照的状态和队列各有 `available`。队列单独查询失败时返回 503，`available: false`。接单属性缺失时为 `null`。

界面把请求、数据和结果按打印机 ID 关联。查看 A 时，只在切换按钮上显示 B 的 `pending_flip` 提示。切到 B 时读取 B 的快照和队列。A 的迟到响应仍归入 A。若同一台的快照也存在先后交错，应用最近一次发出的查询。续打确认框和故障确认框在打开时记录目标打印机，提交、重试和结果提示沿用该目标。

设备续打的任务 ID 来自 `duplex.id`。只有 CUPS 确认第一面完成之后才会进入 `ready`。延长在现有延长窗口内生效，按配置重置截止时间。取消会撤销尚未提交的第二面。第一面仍在运行时会继续占用该打印机，直至 CUPS 确认第一面终止。第二面入队后占用延续到 CUPS 确认完成。同一物理打印机已有手动双面流程时，网页和飞书导出入口返回 409，Bot 提示稍后重试。另一台仍可处理自己的手动双面任务。

续打和报障写入请求必须带 `Idempotency-Key`。相同用户操作的网络重试复用位置、参数和键，新操作生成新键。重复提交已完成的操作会复用原结果，同一键用于不同请求会返回 409。对 `operation_in_progress_or_unknown`，应先刷新原打印机的快照或查询报告，确认结果后再决定是否继续。一次已完成的延长窗口拒绝也会被记录，之后到达窗口时使用一个新键重新发起。

报告类型为 `general`、`paper_jam`、`paper_out`、`consumable`、`print_quality`、`connection`、`other`，可选备注最多 240 字符。`sent` 为飞书确认接收，`failed` 为发送失败，`unknown` 为发送结果不明，`not_configured` 为运维群或 Bot 未配置。报告可在通知期间返回 `sending`，用 GET 查询最终状态。飞书失败时报告仍可按编号查阅。

## 恢复与发布

以一个 GoPrint 实例独占 `goprint-state` 卷运行。待翻面 PDF 与状态存于 `/var/lib/goprint/manual-duplex`，报告与幂等记录存于 `/var/lib/goprint/device-api`。启用前清点并处理两台遗留的旧 hook。保留 CUPS 作业历史和作业状态查询权限，供轮询确认。避免在待翻面期间更改对应的打印机 ID 或 CUPS URI。

GoPrint 重启后继续轮询已知 CUPS 任务。送印结果不确定，或第一面到截止时间仍在运行时，任务进入 `review`，打印机维持占用。如果第一面已完成且翻面等待过期，占用自动释放。确认 CUPS 任务历史和打印机出纸情况后，停止服务，令同一版本的 GoPrint 独占原卷，再按终端中的打印机 ID 与 `duplex.id` 解锁。部署用 Compose 的服务名为 `goprint`。

```sh
docker compose -f docker-compose.yml -f docker-compose.deploy.yml stop goprint
docker compose -f docker-compose.yml -f docker-compose.deploy.yml run --rm --no-deps goprint /app/config.yaml resolve-device-duplex PRINTER_ID DUPLEX_ID
docker compose -f docker-compose.yml -f docker-compose.deploy.yml up -d goprint
```

该操作结束当前待核查流程，未提交的第二面随之删除。需续印时在核对出纸后由运维安排。飞书发送结果不明时保留报告，重启后以 `unknown` 标记，避免重复向群里发送同一故障。

发布前在两台实机检查切换、队列、双机同时待翻面、同机第二笔冲突、CUPS 暂时离线、断线后重试、服务重启、飞书通知失败和正常送达。四项通过后一起启用。应急时可把 `device_api.enabled` 改为 `false`。换回旧版镜像时保留原卷，用 Compose 覆盖旧容器的 `GOPRINT_MANUAL_DUPLEX_STATE_DIR` 为 `/var/lib/goprint/manual-duplex-rollback`，使旧版清理器绕开原目录。在核查占用与出纸前暂停相关打印机的新手动双面送印。恢复新版前清点回退期间的旧任务，再恢复新版的原状态目录。
