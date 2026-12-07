# 打印终端的双面续打与物理取消

接口共用 [打印机终端授权](device-api.md)。完整路径以 `/api/device/v1` 开头。

## 手动双面

`GET /printers` 返回各授权打印机的翻面摘要。查看 A 时，B 的 `pending_flip` 只点亮切换按钮。`GET /printers/{id}/snapshot` 返回当前打印机的详细翻面状态。续打确认框记录打开时的打印机 ID 和 `duplex.id`。

`POST /printers/{id}/duplex/{job_id}/actions/{action}` 使用空请求体。操作可为 `continue`、`extend` 或 `cancel`。CUPS 确认第一面完成后进入 `ready`。提前点击续打时，设备接口及网页续打接口返回 `409 duplex_first_side_pending`，飞书 Bot 提示等待第一面出纸。延长沿用原窗口。取消撤销尚未提交的第二面，第一面继续运行到终止。第二面入队后保持占用，直至完成。同一物理打印机上的后续手动双面请求在网页和飞书导出返回 409，Bot 提示稍后重试。

## 物理取消

在 `device_api.operator_key_sha256` 配置一把独立的运维密钥摘要，部署时默认留空。调用时同时发送 `X-Printer-Device-Key` 和 `X-Printer-Operator-Key`。ESP32 应按需传递运维凭证，避免持久化在公共终端。GoPrint 的 CUPS 凭证还需有取消对应任务的权限。

运维通过 `POST /printers/{id}/jobs/{job_id}/actions/cancel` 取消普通 CUPS 任务，使用空请求体。服务端先向目标 CUPS 查询任务归属。已确认取消返回 200 和 `cancelled`，CUPS 已接收但仍需确认时返回 202 和 `cancel_requested`。随后用 `GET /printers/{id}/jobs/{job_id}` 查询同一任务。请求发出后回执不明时返回 503 和 `cancel_result_unknown`，先查状态再操作。原 `DELETE /api/jobs/{id}` 仍用于删除历史记录。

双面流程的在途任务由双面 API 管理，物理取消接口对受保护任务返回 409 和 `manual_duplex_job`。送印中或待核查时，该打印机可能暂时无法区分普通任务和刚提交的双面任务，此时先核查队列。若必须停止已经入队的双面输出，由运维检查 CUPS 和出纸后处理。第一面确认取消后释放占用，第二面取消进入待核查。

所有写操作都带 `Idempotency-Key`。重试同一次操作应沿用原键。相同键用于不同请求时返回 409。遇到处理结果不明时先查原打印机状态。对于发送 CUPS 命令前的临时故障，恢复后可以复用原键。收到 `duplex_first_side_pending` 后可等第一面完成，再沿用原键重试。操作记录保留 30 天，终端应在本次交互内重试。

## 恢复与上线

待翻面 PDF 与状态位于持久卷的 `/var/lib/goprint/manual-duplex`。启用前清点两台遗留的旧 hook，保留 CUPS 作业历史和查询权限，方便重启后确认在途任务。

确认 CUPS 作业历史和出纸情况后，可以停止服务并用同版本 GoPrint 独占原卷，结束处于待核查状态的指定双面任务。服务和命令共用状态卷上的排他文件锁。如果服务仍在使用原卷，命令会退出并保留任务。

```sh
docker compose -f docker-compose.yml -f docker-compose.deploy.yml stop goprint
docker compose -f docker-compose.yml -f docker-compose.deploy.yml run --rm --no-deps goprint /app/config.yaml resolve-device-duplex PRINTER_ID DUPLEX_ID
docker compose -f docker-compose.yml -f docker-compose.deploy.yml up -d goprint
```

若翻面窗口已过，后台继续跟踪仍在排队、打印或因缺纸而暂停的第一面，直到 CUPS 确认其结束后自动释放。CUPS 暂时无法访问时保留任务并继续查询。CUPS 连续确认找不到原作业超过两分钟，或无法确认送印结果时，进入人工核查。解锁会删除尚未提交的第二面，需续印时由运维核对出纸后安排。回退旧镜像时保留原卷，让旧容器使用 `/var/lib/goprint/manual-duplex-rollback`，避免其清理器处理新版的在途任务。恢复新版前清点回退期间产生的旧任务，再切回原状态目录。

发布前在两台实机验证同机双面冲突、双机同时续打、重启恢复、取消普通任务、越权拒绝，以及 CUPS 断线后结果确认。与 [设备查询和报障](device-api.md) 一起验收后再启用。
