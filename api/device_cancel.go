package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"goprint/config"
	"goprint/cups"

	"github.com/gin-gonic/gin"
	ipp "github.com/phin1x/go-ipp"
)

func registerDeviceCancelRoutes(g *gin.RouterGroup, d config.DeviceAPIConfig) {
	hash, _ := hex.DecodeString(d.OperatorKeySHA256)
	jobs := g.Group("/jobs/:job_id", func(c *gin.Context) {
		keys := c.Request.Header.Values("X-Printer-Operator-Key")
		if len(hash) != sha256.Size || strings.EqualFold(d.OperatorKeySHA256, d.KeySHA256) ||
			len(keys) != 1 || len(keys[0]) == 0 || len(keys[0]) > 256 {
			deviceError(c, http.StatusForbidden, "operator_authorization_required")
			return
		}
		key := sha256.Sum256([]byte(keys[0]))
		if subtle.ConstantTimeCompare(key[:], hash) != 1 {
			deviceError(c, http.StatusForbidden, "operator_authorization_required")
			return
		}
		c.Next()
	})

	jobs.GET("", func(c *gin.Context) {
		id, ok := parseDeviceCUPSJobID(c)
		if !ok {
			return
		}
		printerID := c.Param("id")
		ctx, cancel := context.WithTimeout(c.Request.Context(), deviceReadTimeout)
		defer cancel()
		_, _, job, status, code := readDeviceCUPSJob(ctx, printerID, id)
		if code != "" {
			deviceError(c, status, code)
			return
		}
		c.JSON(http.StatusOK, gin.H{"printer_id": printerID, "job_id": id, "state": job.IPPState()})
	})
	jobs.POST("/actions/cancel", func(c *gin.Context) {
		id, ok := parseDeviceCUPSJobID(c)
		if !ok {
			return
		}
		if _, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 0)); err != nil {
			deviceError(c, http.StatusBadRequest, "unexpected_body")
			return
		}
		withDeviceOperation(c, d.DeviceID, nil, func(_ string) (int, any) {
			return cancelDeviceCUPSJob(c.Request.Context(), c.Param("id"), id)
		}, nil)
	})
}

func parseDeviceCUPSJobID(c *gin.Context) (int, bool) {
	raw := c.Param("job_id")
	id, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		deviceError(c, http.StatusBadRequest, "invalid_job_id")
		return 0, false
	}
	return int(id), true
}

func readDeviceCUPSJob(ctx context.Context, printerID string, jobID int) (*cups.CupsClient, string, *cups.PrintJob, int, string) {
	printer, err := resolvePrinter(printerID)
	if err != nil {
		return nil, "", nil, http.StatusServiceUnavailable, "printer_unavailable"
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		return nil, "", nil, http.StatusServiceUnavailable, "printer_unavailable"
	}
	job, err := client.GetPrintJobDetailsContext(ctx, jobID)
	switch {
	case isCUPSJobNotFoundError(err):
		return nil, "", nil, http.StatusNotFound, "job_not_found"
	case err != nil:
		return nil, "", nil, http.StatusServiceUnavailable, "job_status_unavailable"
	case !strings.EqualFold(job.PrinterID, name):
		return nil, "", nil, http.StatusNotFound, "job_not_found"
	default:
		return client, name, job, 0, ""
	}
}

func cancelDeviceCUPSJob(ctx context.Context, printerID string, jobID int) (int, any) {
	result := gin.H{"printer_id": printerID, "job_id": jobID}
	ctx = context.WithoutCancel(ctx)
	lookupCtx, stopLookup := context.WithTimeout(ctx, deviceReadTimeout)
	client, name, job, status, code := readDeviceCUPSJob(lookupCtx, printerID, jobID)
	stopLookup()
	if code != "" {
		result["error"] = code
		if status == http.StatusServiceUnavailable {
			return status, retryableDeviceResponse{result}
		}
		return status, result
	}
	if job.RawState == int(ipp.JobStateCanceled) {
		result["state"] = "cancelled"
		return http.StatusOK, result
	}
	if job.RawState < int(ipp.JobStatePending) || job.RawState > int(ipp.JobStateStopped) {
		result["error"] = "job_not_cancellable"
		return http.StatusConflict, result
	}
	protected, err := duplexProtectsCUPSJob(printerSubmitKey(client, name), strconv.Itoa(jobID))
	if err != nil {
		result["error"] = "device_store_unavailable"
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	if protected {
		result["error"] = "manual_duplex_job"
		return http.StatusConflict, result
	}

	cancelCtx, stopCancel := context.WithTimeout(ctx, deviceReadTimeout)
	cancelErr := client.CancelJobContext(cancelCtx, jobID)
	stopCancel()
	confirmCtx, stopConfirm := context.WithTimeout(ctx, deviceReadTimeout)
	defer stopConfirm()
	observed, readErr := client.GetPrintJobDetailsContext(confirmCtx, jobID)
	if readErr == nil && strings.EqualFold(observed.PrinterID, name) {
		switch observed.RawState {
		case int(ipp.JobStateCanceled):
			result["state"] = "cancelled"
			return http.StatusOK, result
		case int(ipp.JobStateCompleted), int(ipp.JobStateAborted):
			result["state"] = observed.IPPState()
			result["error"] = "job_not_cancellable"
			return http.StatusConflict, result
		}
	}
	if cancelErr == nil {
		result["state"] = "cancel_requested"
		return http.StatusAccepted, result
	}
	var rejected ipp.IPPError
	if errors.As(cancelErr, &rejected) && rejected.Status >= 0x0400 && rejected.Status < 0x0500 {
		result["error"] = "cups_cancel_rejected"
		return http.StatusConflict, result
	}
	result["error"] = "cancel_result_unknown"
	return http.StatusServiceUnavailable, result
}

func duplexProtectsCUPSJob(key, jobID string) (bool, error) {
	manualDuplexStore.Lock()
	defer manualDuplexStore.Unlock()
	jobs, err := listDuplexLocked()
	if err != nil {
		return false, err
	}
	for _, job := range jobs {
		if job.Phase == "" {
			if job.JobID == jobID && duplexTarget(job.PrinterID) == key && (job.ActionInProgress || time.Now().Before(job.ExpiresAt)) {
				return true, nil
			}
			continue
		}
		if job.PhysicalKey == key && (job.JobID == jobID || job.SecondJobID == jobID ||
			job.Phase == duplexSendingFirst || job.Phase == duplexSendingSecond || job.Phase == duplexReview) {
			return true, nil
		}
	}
	return false, nil
}
