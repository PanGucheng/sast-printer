package api

import (
	"context"
	"errors"
	"fmt"
	"goprint/config"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	ipp "github.com/phin1x/go-ipp"
)

// pendingJobTracker 跟踪所有 pending 的任务
type pendingJobTracker struct {
	mu    sync.RWMutex
	jobs  map[trackedJobKey]*trackedJob
	store *bitableJobStore
	cfg   *config.Config
}

type trackedJobKey struct {
	PrinterID string
	JobID     string
}

type trackedJob struct {
	JobID        string
	PrinterID    string
	RecordStatus string
	LastCheck    time.Time
}

var (
	jobTracker *pendingJobTracker
	once       sync.Once
)

func InitJobStatusPoller(cfg *config.Config) *pendingJobTracker {
	return initJobStatusPoller(cfg)
}

// initJobStatusPoller 初始化任务状态轮询器
func initJobStatusPoller(cfg *config.Config) *pendingJobTracker {
	once.Do(func() {
		tracker := &pendingJobTracker{
			jobs: make(map[trackedJobKey]*trackedJob),
			cfg:  cfg,
		}

		store, err := newBitableJobStore(cfg)
		if err != nil {
			log.Printf("[job-poller] bitable store init failed: %v", err)
			return
		}
		tracker.store = store
		jobTracker = tracker
		tracker.restorePendingJobs()

		// 启动后台轮询 goroutine
		go tracker.pollLoop()
	})

	return jobTracker
}

// AddPendingJob 记录一个 pending 任务
func (t *pendingJobTracker) AddPendingJob(jobID, printerID string) {
	t.AddPendingJobWithStatus(jobID, printerID, "pending")
}

func (t *pendingJobTracker) AddPendingJobWithStatus(jobID, printerID, recordStatus string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.jobs[trackedJobKey{printerID, jobID}] = &trackedJob{
		JobID:        jobID,
		PrinterID:    printerID,
		RecordStatus: normalizedJobStatus(recordStatus),
		LastCheck:    time.Now(),
	}

	log.Printf("[job-poller] tracked pending job job_id=%s printer=%s record_status=%s", jobID, printerID, recordStatus)
}

func (t *pendingJobTracker) restorePendingJobs() {
	if t == nil || t.store == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	jobs, err := t.store.ListTrackableJobs(ctx)
	if err != nil {
		log.Printf("[job-poller] failed to restore pending jobs: %v", err)
		return
	}

	if len(jobs) == 0 {
		log.Printf("[job-poller] no pending jobs to restore")
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	for _, j := range jobs {
		t.jobs[trackedJobKey{j.PrinterID, j.JobID}] = &trackedJob{
			JobID:        j.JobID,
			PrinterID:    j.PrinterID,
			RecordStatus: j.Status,
			LastCheck:    time.Now(),
		}
	}
	log.Printf("[job-poller] restored pending jobs count=%d", len(jobs))
}

// pollLoop 后台轮询循环，定期检查任务状态
func (t *pendingJobTracker) pollLoop() {
	statusTicker := time.NewTicker(30 * time.Second) // 检查间隔
	defer statusTicker.Stop()

	for {
		select {
		case <-statusTicker.C:
			t.checkPendingJobs()
		}
	}
}

// checkPendingJobs 检查所有 pending 任务的状态
func (t *pendingJobTracker) checkPendingJobs() {
	if t == nil || t.store == nil {
		return
	}

	t.mu.RLock()
	jobsCopy := make(map[trackedJobKey]*trackedJob)
	for k, v := range t.jobs {
		jobsCopy[k] = v
	}
	t.mu.RUnlock()

	for key, tracked := range jobsCopy {
		jobID := key.JobID
		// 获取任务状态
		cupsJobID, err := strconv.Atoi(strings.TrimSpace(jobID))
		if err != nil {
			log.Printf("[job-poller] invalid job_id format job_id=%s err=%v", jobID, err)
			t.removePendingJob(key)
			continue
		}

		printerCfg, err := resolvePrinter(tracked.PrinterID)
		if err != nil {
			log.Printf("[job-poller] failed to resolve printer printer_id=%s err=%v", tracked.PrinterID, err)
			continue
		}

		cupsClient, _, err := newCupsClientForPrinter(printerCfg)
		if err != nil {
			log.Printf("[job-poller] failed to create cups client printer_id=%s err=%v", tracked.PrinterID, err)
			continue
		}

		job, err := cupsClient.GetPrintJobDetails(cupsJobID)
		if err != nil {
			if isCUPSJobNotFoundError(err) {
				if tracked.RecordStatus == "pending_manual_continue" {
					log.Printf("[job-poller] manual duplex first pass purged from CUPS job_id=%s, stop tracking", jobID)
					t.removePendingJob(key)
					continue
				}
				log.Printf("[job-poller] job no longer exists in CUPS, marking completed job_id=%s err=%v", jobID, err)
				if t.updateBitableJobStatus(tracked.PrinterID, jobID, "completed") {
					t.removePendingJob(key)
				}
				continue
			}
			log.Printf("[job-poller] failed to get job details job_id=%s err=%v", jobID, err)
			continue
		}

		oldStatus := "checking"
		if tracked != nil {
			oldStatus = fmt.Sprintf("job_id=%s printer=%s", tracked.JobID, tracked.PrinterID)
		}

		log.Printf("[job-poller] status check %s status=%s", oldStatus, job.Status)

		// CUPS can resume stopped jobs. Only terminal states end tracking.
		switch job.Status {
		case "completed", "cancelled", "aborted":
			if tracked.RecordStatus == "pending_manual_continue" && job.Status == "completed" {
				log.Printf("[job-poller] manual duplex first pass completed job_id=%s, keep record waiting for continue", jobID)
				t.removePendingJob(key)
				continue
			}

			log.Printf("[job-poller] job completed job_id=%s old_status=pending new_status=%s", jobID, job.Status)
			if !t.updateBitableJobStatus(tracked.PrinterID, jobID, job.Status) {
				continue
			}
			t.removePendingJob(key)
		}
	}
}

func isCUPSJobNotFoundError(err error) bool {
	var ippErr ipp.IPPError
	return errors.As(err, &ippErr) && ippErr.Status == ipp.StatusErrorNotFound
}

func (t *pendingJobTracker) updateBitableJobStatus(printerID, jobID, status string) bool {
	for attempt := 1; attempt <= 3; attempt++ {
		updateCtx, updateCancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := t.store.UpdateJobStatus(updateCtx, printerID, jobID, status)
		updateCancel()

		if err == nil {
			if attempt > 1 {
				log.Printf("[job-poller] updated job status after retry job_id=%s status=%s attempts=%d", jobID, status, attempt)
			} else {
				log.Printf("[job-poller] updated job status in bitable job_id=%s status=%s", jobID, status)
			}
			return true
		}
		log.Printf("[job-poller] update attempt %d/3 failed job_id=%s err=%v", attempt, jobID, err)
		if attempt < 3 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	log.Printf("[job-poller] failed to update job status after 3 attempts, keeping in tracker job_id=%s", jobID)
	return false
}

// removePendingJob 移除对 pending 任务的跟踪
func (t *pendingJobTracker) removePendingJob(key trackedJobKey) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if _, exists := t.jobs[key]; exists {
		delete(t.jobs, key)
		log.Printf("[job-poller] stopped tracking job_id=%s printer=%s", key.JobID, key.PrinterID)
	}
}

func (t *pendingJobTracker) RemovePendingJob(printerID, jobID string) {
	t.removePendingJob(trackedJobKey{printerID, jobID})
}

// GetPendingJobCount 获取正在跟踪的 pending 任务数
func (t *pendingJobTracker) GetPendingJobCount() int {
	if t == nil {
		return 0
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	return len(t.jobs)
}
