package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"goprint/config"

	"github.com/gin-gonic/gin"
)

type deviceDuplexSummary struct {
	State               string     `json:"state"`
	PendingFlip         bool       `json:"pending_flip"`
	ID                  string     `json:"id,omitempty"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	ExtendWindowSeconds int        `json:"extend_window_seconds,omitempty"`
}

func deviceDuplexSummaries(ids []config.DevicePrinter) map[string]deviceDuplexSummary {
	manualDuplexStore.Lock()
	jobs, err := listDuplexLocked()
	manualDuplexStore.Unlock()
	summaries := make(map[string]deviceDuplexSummary, len(ids))
	for _, p := range ids {
		key := duplexTarget(p.ID)
		summary := deviceDuplexSummary{State: "none"}
		if err != nil || key == "" {
			summary.State = "unavailable"
		} else {
			for _, job := range jobs {
				if job.PhysicalKey == key {
					summary = summarizeDeviceDuplex(job)
					break
				}
				if job.Phase == "" && duplexTarget(job.PrinterID) == key && (time.Now().Before(job.ExpiresAt) || job.ActionInProgress) {
					summary.State = "legacy_busy"
				}
			}
		}
		summaries[p.ID] = summary
	}
	return summaries
}

func summarizeDeviceDuplex(job storedDuplex) deviceDuplexSummary {
	s := deviceDuplexSummary{State: string(job.Phase), ID: job.publicID()}
	if job.Phase == duplexReady || job.Phase == duplexWaiting {
		if time.Now().Before(job.ExpiresAt) {
			expires := job.ExpiresAt.UTC()
			s.ExpiresAt = &expires
			s.ExtendWindowSeconds = manualDuplexExtendWindowSeconds()
			s.PendingFlip = job.Phase == duplexReady && !job.ActionInProgress
		} else if job.Phase == duplexReady {
			s.State = "expired"
		}
	}
	return s
}

func findDeviceDuplex(printerID, publicID string) (storedDuplex, bool, error) {
	key := duplexTarget(printerID)
	manualDuplexStore.Lock()
	defer manualDuplexStore.Unlock()
	jobs, err := listDuplexLocked()
	for _, job := range jobs {
		if key != "" && job.PhysicalKey == key && job.publicID() == publicID {
			return job, true, nil
		}
	}
	return storedDuplex{}, false, err
}

func registerDeviceDuplexRoutes(g *gin.RouterGroup, d config.DeviceAPIConfig) {
	g.POST("/duplex/:job_id/actions/:action", func(c *gin.Context) {
		id, job, action := c.Param("id"), c.Param("job_id"), c.Param("action")
		switch action {
		case "continue", "extend", "cancel":
		default:
			deviceError(c, http.StatusNotFound, "unknown_duplex_action")
			return
		}
		if !manualDuplexTokenValid(job) {
			deviceError(c, http.StatusNotFound, "duplex_job_not_found")
			return
		}
		if _, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 0)); err != nil {
			deviceError(c, http.StatusBadRequest, "unexpected_body")
			return
		}
		withDeviceOperation(c, d.DeviceID, nil, func(_ string) (int, any) {
			return runDeviceDuplexAction(c.Request.Context(), id, job, action)
		}, nil)
	})
}

func runDeviceDuplexAction(ctx context.Context, id, jobID, action string) (int, any) {
	result := gin.H{"printer_id": id, "duplex_id": jobID, "action": action}
	job, found, err := findDeviceDuplex(id, jobID)
	if err != nil {
		result["error"] = "device_store_unavailable"
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	if !found {
		result["error"] = "duplex_job_not_found"
		return http.StatusNotFound, result
	}
	if action == "extend" {
		pending, ok, err := extendManualDuplexPending(job.Token)
		if !ok || err != nil {
			result["error"] = "duplex_extension_unavailable"
			return http.StatusConflict, result
		}
		result["duplex"] = summarizeDeviceDuplex(storedDuplex{job.Token, pending})
		go syncManualDuplexExpireAtToBitable(pending.PrinterID, pending.JobID, pending.ExpiresAt)
		return http.StatusOK, result
	}
	pending, err := claimManualDuplexAction(job.Token, action == "cancel")
	switch {
	case errors.Is(err, errDuplexWaiting):
		result["error"] = "duplex_first_side_pending"
		return http.StatusConflict, retryableDeviceResponse{result}
	case errors.Is(err, errDuplexActionUnavailable):
		result["error"] = "duplex_action_unavailable"
		return http.StatusConflict, result
	case err != nil:
		log.Printf("[manual-duplex] claim device action: %v", err)
		result["error"] = "device_store_unavailable"
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	defer releaseManualDuplexPending(job.Token)

	if action == "cancel" {
		if err := cancelManualDuplexClaim(job.Token, pending); err != nil {
			result["error"] = "device_store_unavailable"
			return http.StatusServiceUnavailable, retryableDeviceResponse{result}
		}
		result["state"] = "cancelled"
		go syncDeviceDuplexHistory(pending, "")
		return http.StatusOK, result
	}
	printer, err := resolvePrinter(pending.PrinterID)
	if err != nil {
		result["error"] = "duplex_submission_unavailable"
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		result["error"] = "duplex_submission_unavailable"
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	submitCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), pending.ExpiresAt)
	defer cancel()
	secondID, retryable, err := submitManualDuplexSecond(submitCtx, job.Token, pending, client, name)
	if err == nil {
		result["state"] = string(duplexSecondQueued)
		result["second_job_id"] = secondID
		go syncDeviceDuplexHistory(pending, secondID)
		return http.StatusCreated, result
	}
	if errors.Is(err, errDuplexReview) {
		result["error"] = "manual_duplex_review_required"
		return http.StatusServiceUnavailable, result
	}
	result["error"] = "duplex_submission_unavailable"
	if retryable {
		return http.StatusServiceUnavailable, retryableDeviceResponse{result}
	}
	return http.StatusServiceUnavailable, result
}

func syncDeviceDuplexHistory(pending manualDuplexPending, secondID string) {
	cfg := getConfig()
	if cfg == nil {
		return
	}
	tracker := initJobStatusPoller(cfg)
	if secondID == "" {
		if tracker != nil {
			tracker.RemovePendingJob(pending.PrinterID, pending.JobID)
		}
		if cfg.JobStore.Enabled {
			if err := updateBotJobStatus(cfg, pending.PrinterID, pending.JobID, "cancelled"); err != nil {
				log.Printf("[device-api] update cancelled duplex history: %v", err)
			}
		}
		return
	}
	if tracker != nil {
		tracker.AddPendingJob(secondID, pending.PrinterID)
	}
	if cfg.JobStore.Enabled {
		if err := updateBotManualDuplexContinued(cfg, pending.PrinterID, pending.JobID, secondID); err != nil {
			log.Printf("[device-api] update continued duplex history: %v", err)
		}
	}
}
