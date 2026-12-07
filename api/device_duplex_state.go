package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"goprint/cups"

	"github.com/gin-gonic/gin"
	ipp "github.com/phin1x/go-ipp"
)

type duplexPhase string

const (
	duplexSendingFirst  duplexPhase = "submitting_first"
	duplexWaiting       duplexPhase = "waiting_first_side"
	duplexReady         duplexPhase = "ready"
	duplexSendingSecond duplexPhase = "submitting_second"
	duplexSecondQueued  duplexPhase = "second_queued"
	duplexCancelled     duplexPhase = "cancelled_waiting_first"
	duplexReview        duplexPhase = "review"
)

var errDuplexBusy = errors.New("printer already has a manual duplex job; retry later")
var errDuplexReview = errors.New("manual duplex submission requires operator review")

func respondManualDuplexSubmitError(c *gin.Context, id string, err error) {
	status := 503
	code := "failed to submit first pass for manual duplex"
	if err == errDuplexBusy {
		status = 409
		code = "manual_duplex_busy"
	} else if err == errDuplexReview {
		code = "manual_duplex_review_required"
	}
	c.JSON(status, gin.H{"error": code, "printer_id": id, "details": err.Error()})
}

type storedDuplex struct {
	Token string
	manualDuplexPending
}

func (job storedDuplex) dir() string {
	return filepath.Join(manualDuplexStateDir(), job.Token)
}

func (job storedDuplex) publicID() string {
	hash := sha256.Sum256([]byte("device-duplex:" + job.Token))
	return hex.EncodeToString(hash[:16])
}

func duplexTarget(id string) string {
	printer, err := resolvePrinter(id)
	if err != nil {
		return ""
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		return ""
	}
	return printerSubmitKey(client, name)
}

func deviceManagesTarget(key string) bool {
	cfg := getConfig()
	if cfg == nil || !cfg.DeviceAPI.Enabled {
		return false
	}
	for _, printer := range cfg.DeviceAPI.Printers {
		if duplexTarget(printer.ID) == key {
			return true
		}
	}
	return false
}

func listDuplexLocked() ([]storedDuplex, error) {
	root := manualDuplexStateDir()
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var jobs []storedDuplex
	for _, entry := range entries {
		if !entry.IsDir() || !manualDuplexTokenValid(entry.Name()) {
			continue
		}
		job, err := readManualDuplexPending(filepath.Join(root, entry.Name()))
		if os.IsNotExist(err) {
			// No metadata means staging stopped before any CUPS request.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read manual duplex state: %w", err)
		}
		jobs = append(jobs, storedDuplex{entry.Name(), job})
	}
	return jobs, nil
}

func checkDuplexReservationLocked(key string, managed bool) error {
	jobs, err := listDuplexLocked()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.PhysicalKey == key || (managed && job.Phase == "" && duplexTarget(job.PrinterID) == key && (time.Now().Before(job.ExpiresAt) || job.ActionInProgress)) {
			return errDuplexBusy
		}
	}
	return nil
}

func submitManualDuplex(ctx context.Context, client *cups.CupsClient, printerName, printerID, first, second, title, openID string, pages int) (string, string, time.Time, error) {
	key := printerSubmitKey(client, printerName)
	managed := deviceManagesTarget(key)
	manualDuplexStore.Lock()
	err := checkDuplexReservationLocked(key, managed)
	manualDuplexStore.Unlock()
	if err != nil {
		return "", "", time.Time{}, err
	}
	opts := cups.PrintOptions{Copies: 1, Title: printJobTitle(title)}
	if !managed {
		id, err := submitToPrinter(ctx, client, printerName, first, opts)
		if err != nil {
			return "", "", time.Time{}, err
		}
		token, expires, err := saveManualDuplexPending(id, printerID, second, 1, openID, pages)
		return id, token, expires, err
	}
	item := manualDuplexPending{PrinterID: printerID, PhysicalKey: key, Phase: duplexSendingFirst, Title: opts.Title, OpenID: openID, Copies: 1, PageCount: pages}
	token, expires, err := stageManualDuplex(item, second, func() error {
		return checkDuplexReservationLocked(key, true)
	})
	if err != nil {
		return "", "", time.Time{}, err
	}
	id, attempted, err := submitToPrinterDetailed(ctx, client, printerName, first, opts)
	if err != nil && !attempted {
		deleteManualDuplexPending(token)
		return "", "", time.Time{}, err
	}
	next := duplexWaiting
	if err != nil || !validCUPSJobID(id) {
		next = duplexReview
	}
	if err := updateDuplexSubmission(token, next, id); err != nil {
		log.Printf("[manual-duplex] persist first submission result: %v", err)
		return "", "", time.Time{}, errDuplexReview
	}
	if next == duplexReview {
		return "", "", time.Time{}, errDuplexReview
	}
	return id, token, expires, nil
}

func validCUPSJobID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 32)
	return err == nil && n > 0
}

func updateDuplexSubmission(token string, phase duplexPhase, id string) error {
	manualDuplexStore.Lock()
	defer manualDuplexStore.Unlock()
	dir := filepath.Join(manualDuplexStateDir(), token)
	job, err := readManualDuplexPending(dir)
	if err != nil {
		return err
	}
	if job.Phase == duplexSendingFirst {
		job.JobID = id
	}
	if phase == duplexSecondQueued {
		job.SecondJobID = id
	}
	job.Phase = phase
	job.PhaseSince = time.Now()
	job.CUPSMissingSince = time.Time{}
	job.ActionInProgress = phase == duplexReady
	return writeManualDuplexPending(dir, job)
}

// The retry flag indicates that the caller can try again without repeating a CUPS submission.
func submitManualDuplexSecond(ctx context.Context, token string, job manualDuplexPending, client *cups.CupsClient, name string) (string, bool, error) {
	opts := cups.PrintOptions{Copies: job.Copies, Title: job.Title}
	if job.Phase == "" {
		id, err := submitToPrinter(ctx, client, name, job.RemainingFilePath, opts)
		if err == nil {
			deleteManualDuplexPending(token)
		}
		return id, false, err
	}
	if job.PhysicalKey != printerSubmitKey(client, name) {
		if err := updateDuplexSubmission(token, duplexReview, ""); err != nil {
			log.Printf("[manual-duplex] persist changed CUPS target: %v", err)
		}
		return "", false, errDuplexReview
	}
	// The claim was persisted before this transition. Only its owner may submit.
	if err := updateDuplexSubmission(token, duplexSendingSecond, ""); err != nil {
		return "", true, err
	}
	id, attempted, submitErr := submitToPrinterDetailed(ctx, client, name, job.RemainingFilePath, opts)
	next := duplexSecondQueued
	if submitErr != nil && !attempted {
		next = duplexReady
	} else if submitErr != nil || !validCUPSJobID(id) {
		next = duplexReview
	}
	if err := updateDuplexSubmission(token, next, id); err != nil {
		log.Printf("[manual-duplex] persist second submission result: %v", err)
		return "", false, errDuplexReview
	}
	if next == duplexReview {
		return "", false, errDuplexReview
	}
	return id, next == duplexReady, submitErr
}

func cancelManualDuplexClaim(token string, pending manualDuplexPending) error {
	manualDuplexStore.Lock()
	defer manualDuplexStore.Unlock()
	dir := filepath.Join(manualDuplexStateDir(), token)
	if pending.Phase == duplexWaiting {
		pending.Phase = duplexCancelled
		pending.PhaseSince = time.Now()
		pending.CUPSMissingSince = time.Time{}
		pending.ActionInProgress = false
		if err := writeManualDuplexPending(dir, pending); err != nil {
			return err
		}
		_ = os.Remove(filepath.Join(dir, "remaining.pdf"))
		return nil
	}
	return closeDuplexDirectory(dir)
}

func closeDuplexDirectory(dir string) error {
	closed := dir + ".closed"
	if err := os.Rename(dir, closed); err != nil {
		return err
	}
	if err := os.RemoveAll(closed); err != nil {
		log.Printf("[manual-duplex] clean closed directory: %v", err)
	}
	return nil
}

// ResolveDeviceDuplex releases a review job after an operator checks CUPS and the output tray.
func ResolveDeviceDuplex(printerID, jobID string) error {
	lock, err := LockManualDuplexStore()
	if err != nil {
		return err
	}
	defer lock.Close()
	job, found, err := findDeviceDuplex(printerID, jobID)
	if err != nil {
		return err
	}
	if !found || (job.Phase != duplexReview && job.Phase != duplexSendingFirst && job.Phase != duplexSendingSecond) {
		return errors.New("printer and duplex ID do not identify a job requiring review")
	}
	return closeDuplexDirectory(job.dir())
}

func InitDeviceDuplex(ctx context.Context) error {
	manualDuplexStore.Lock()
	jobs, err := listDuplexLocked()
	if err == nil {
		for _, job := range jobs {
			if job.Phase == "" {
				continue
			}
			if job.Phase == duplexSendingFirst || job.Phase == duplexSendingSecond {
				job.Phase = duplexReview
			} else if !job.ActionInProgress {
				continue
			}
			job.ActionInProgress = false
			if err = writeManualDuplexPending(job.dir(), job.manualDuplexPending); err != nil {
				break
			}
		}
	}
	manualDuplexStore.Unlock()
	if err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			reconcileDeviceDuplex(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func reconcileDeviceDuplex(ctx context.Context) {
	manualDuplexStore.Lock()
	jobs, err := listDuplexLocked()
	manualDuplexStore.Unlock()
	if err != nil {
		log.Printf("[manual-duplex] reconciliation: %v", err)
		return
	}
	// Bound each printer's lookup independently so an unavailable CUPS host cannot stall the other printer.
	done := make(chan struct{}, len(jobs))
	for _, job := range jobs {
		go func(job storedDuplex) {
			reconcileDuplexJob(ctx, job)
			done <- struct{}{}
		}(job)
	}
	for range jobs {
		<-done
	}
}

type duplexJobStatus uint8

const (
	duplexJobUnavailable duplexJobStatus = iota
	duplexJobMissing
	duplexJobUncertain
	duplexJobActive
	duplexJobCompleted
	duplexJobAborted
)

const duplexMissingGrace = 2 * time.Minute

func reconcileDuplexJob(ctx context.Context, job storedDuplex) {
	if job.ActionInProgress {
		return
	}
	now := time.Now()
	next := job.Phase
	var missingSince time.Time
	switch job.Phase {
	case duplexReady:
		if now.Before(job.ExpiresAt) {
			return
		}
		next = ""
	case duplexWaiting, duplexCancelled, duplexSecondQueued:
		id := job.JobID
		if job.Phase == duplexSecondQueued {
			id = job.SecondJobID
		}
		switch duplexCUPSStatus(ctx, job, id) {
		case duplexJobCompleted:
			next = ""
			if job.Phase == duplexWaiting && now.Before(job.ExpiresAt) {
				next = duplexReady
			}
		case duplexJobAborted:
			next = ""
			if job.Phase == duplexSecondQueued {
				next = duplexReview
			}
		case duplexJobMissing:
			missingSince = job.CUPSMissingSince
			if missingSince.IsZero() {
				missingSince = now
			}
			if now.Sub(missingSince) >= duplexMissingGrace {
				next = duplexReview
			}
		case duplexJobUncertain:
			next = duplexReview
		case duplexJobActive, duplexJobUnavailable:
			// An expired flip window or intermittent lookup cannot establish that printing stopped.
		}
	default:
		return
	}
	if next == job.Phase && missingSince.Equal(job.CUPSMissingSince) {
		return
	}
	manualDuplexStore.Lock()
	defer manualDuplexStore.Unlock()
	current, err := readManualDuplexPending(job.dir())
	if err != nil || current.ActionInProgress || current.Phase != job.Phase ||
		!current.ExpiresAt.Equal(job.ExpiresAt) || !current.PhaseSince.Equal(job.PhaseSince) ||
		!current.CUPSMissingSince.Equal(job.CUPSMissingSince) {
		return
	}
	if next == "" {
		err = closeDuplexDirectory(job.dir())
	} else {
		if next != current.Phase {
			current.Phase = next
			current.PhaseSince = now
		}
		current.CUPSMissingSince = missingSince
		err = writeManualDuplexPending(job.dir(), current)
	}
	if err != nil {
		log.Printf("[manual-duplex] could not persist %s transition for printer %q: %v", next, job.PrinterID, err)
	}
}

func duplexCUPSStatus(ctx context.Context, job storedDuplex, id string) duplexJobStatus {
	if !validCUPSJobID(id) {
		return duplexJobUncertain
	}
	printer, err := resolvePrinter(job.PrinterID)
	if err != nil {
		return duplexJobUnavailable
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		return duplexJobUnavailable
	}
	if printerSubmitKey(client, name) != job.PhysicalKey {
		return duplexJobUncertain
	}
	number, _ := strconv.Atoi(id)
	ctx, cancel := context.WithTimeout(ctx, deviceReadTimeout)
	defer cancel()
	status, err := client.GetPrintJobDetailsContext(ctx, number)
	switch {
	case isCUPSJobNotFoundError(err):
		return duplexJobMissing
	case err != nil:
		return duplexJobUnavailable
	case !strings.EqualFold(status.PrinterID, name):
		return duplexJobUncertain
	}
	switch status.RawState {
	case int(ipp.JobStateCompleted):
		if strings.Contains(status.Reason, "job-completed-with-errors") {
			return duplexJobAborted
		}
		return duplexJobCompleted
	case int(ipp.JobStateCanceled), int(ipp.JobStateAborted):
		return duplexJobAborted
	case int(ipp.JobStatePending), int(ipp.JobStateHeld), int(ipp.JobStateProcessing), int(ipp.JobStateStopped):
		return duplexJobActive
	default:
		return duplexJobUnavailable
	}
}
