package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"goprint/config"

	"github.com/gin-gonic/gin"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type deviceReportInput struct {
	Category string `json:"category"`
	Comment  string `json:"comment,omitempty"`
}

type deviceReport struct {
	ID           string              `json:"report_id"`
	PrinterID    string              `json:"printer_id"`
	DeviceID     string              `json:"device_id"`
	Category     string              `json:"category"`
	Comment      string              `json:"comment,omitempty"`
	ObservedAt   time.Time           `json:"observed_at"`
	Status       devicePrinterStatus `json:"status"`
	Notification string              `json:"notification_status"`
}

var activeDeviceReports = make(map[string]bool)

func reportFile(id string) string {
	return filepath.Join(deviceStateDir(), "reports", id+".json")
}

func registerDeviceReportRoutes(g *gin.RouterGroup, cfg *config.Config) {
	g.POST("/reports", func(c *gin.Context) {
		var input deviceReportInput
		if !decodeDeviceJSON(c, &input) {
			return
		}
		switch input.Category {
		case "general", "paper_jam", "paper_out", "consumable", "print_quality", "connection", "other":
		default:
			deviceError(c, http.StatusBadRequest, "invalid_report_category")
			return
		}
		input.Comment = strings.TrimSpace(input.Comment)
		if utf8.RuneCountInString(input.Comment) > 240 {
			deviceError(c, http.StatusBadRequest, "report_comment_too_long")
			return
		}
		payload, _ := json.Marshal(input)
		id := c.Param("id")
		deviceID := cfg.DeviceAPI.DeviceID
		withDeviceOperation(c, deviceID, payload, func(operationID string) (int, any) {
			return createDeviceReport(c.Request.Context(), cfg, id, operationID, input, notifyDeviceReport)
		}, func(operationID string) (int, any) {
			report, err := readDeviceReport(deviceReportID(operationID))
			switch {
			case errors.Is(err, os.ErrNotExist):
				return 0, nil
			case err != nil:
				log.Printf("[device-api] recover report: %v", err)
				return http.StatusServiceUnavailable, gin.H{"error": "device_store_unavailable"}
			case report.DeviceID != deviceID || report.PrinterID != id ||
				report.Category != input.Category || report.Comment != input.Comment:
				return http.StatusConflict, gin.H{"error": "idempotency_key_reused"}
			default:
				return http.StatusCreated, report
			}
		})
	})
	g.GET("/reports/:report_id", func(c *gin.Context) {
		id := c.Param("report_id")
		if !manualDuplexTokenValid(id) {
			deviceError(c, http.StatusNotFound, "report_not_found")
			return
		}
		report, err := readDeviceReport(id)
		if os.IsNotExist(err) || (err == nil && (report.DeviceID != cfg.DeviceAPI.DeviceID || report.PrinterID != c.Param("id"))) {
			deviceError(c, http.StatusNotFound, "report_not_found")
			return
		}
		if err != nil {
			deviceStoreError(c, err)
			return
		}
		c.JSON(http.StatusOK, report)
	})
}

func deviceReportID(operationID string) string {
	return deviceDigest("report:" + operationID)[:32]
}

func createDeviceReport(ctx context.Context, cfg *config.Config, printerID, operationID string, input deviceReportInput, notify func(context.Context, *config.Config, deviceReport) string) (int, any) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deviceReadTimeout)
	status := readDevicePrinterStatus(readCtx, printerID)
	cancel()
	report := deviceReport{
		ID: deviceReportID(operationID), PrinterID: printerID, DeviceID: cfg.DeviceAPI.DeviceID,
		Category: input.Category, Comment: input.Comment, ObservedAt: time.Now().UTC(),
		Status: status, Notification: "not_configured",
	}
	if cfg.Bot.Enabled && strings.TrimSpace(cfg.DeviceAPI.ReportChatID) != "" {
		report.Notification = "sending"
	}
	filename := reportFile(report.ID)
	deviceStateMu.Lock()
	activeDeviceReports[filename] = true
	err := writeDeviceState(filename, report)
	deviceStateMu.Unlock()
	defer func() {
		deviceStateMu.Lock()
		delete(activeDeviceReports, filename)
		deviceStateMu.Unlock()
	}()
	if err != nil {
		log.Printf("[device-api] persist report: %v", err)
		return http.StatusServiceUnavailable, retryableDeviceResponse{gin.H{"error": "device_store_unavailable", "printer_id": printerID}}
	}
	if report.Notification != "sending" {
		return http.StatusCreated, report
	}
	sendCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer stop()
	report.Notification = notify(sendCtx, cfg, report)
	deviceStateMu.Lock()
	err = writeDeviceState(filename, report)
	deviceStateMu.Unlock()
	if err != nil {
		log.Printf("[device-api] persist notification outcome for report %s: %v", report.ID, err)
		report.Notification = "unknown"
	}
	return http.StatusCreated, report
}

func notifyDeviceReport(ctx context.Context, cfg *config.Config, report deviceReport) string {
	client, err := newFeishuClient(cfg)
	if err != nil {
		log.Printf("[device-api] initialize report notifier: %v", err)
		return "failed"
	}
	text := fmt.Sprintf("打印机故障上报\n报告编号 %s\n打印机 %s\n终端 %s\n类型 %s\nCUPS 可用 %t · 状态 %s · 原因 %s",
		report.ID, report.PrinterID, report.DeviceID, report.Category, report.Status.Available,
		report.Status.State, strings.Join(report.Status.Reasons, ", "))
	if report.Comment != "" {
		text += "\n备注 " + report.Comment
	}
	text = strings.NewReplacer("&", "＆", "<", "＜", ">", "＞").Replace(text)
	content, _ := json.Marshal(map[string]string{"text": text})
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(strings.TrimSpace(cfg.DeviceAPI.ReportChatID)).
			MsgType("text").
			Content(string(content)).
			Uuid(report.ID).
			Build()).
		Build()
	resp, err := client.Im.V1.Message.Create(ctx, req)
	if err != nil {
		log.Printf("[device-api] Feishu result unknown for report %s: %v", report.ID, err)
		return "unknown"
	}
	if !resp.Success() {
		log.Printf("[device-api] Feishu rejected report %s: code=%d", report.ID, resp.Code)
		return "failed"
	}
	return "sent"
}

func readDeviceReport(id string) (deviceReport, error) {
	deviceStateMu.Lock()
	defer deviceStateMu.Unlock()

	var report deviceReport
	filename := reportFile(id)
	if err := readDeviceState(filename, &report); err != nil {
		return report, err
	}
	if report.ID != id || report.DeviceID == "" || report.PrinterID == "" || report.ObservedAt.IsZero() {
		return report, fmt.Errorf("invalid stored report %s", id)
	}
	if report.Notification == "sending" && !activeDeviceReports[filename] {
		report.Notification = "unknown"
		return report, writeDeviceState(filename, report)
	}
	return report, nil
}
