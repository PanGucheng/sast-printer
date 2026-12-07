package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"goprint/api/submitqueue"

	ipp "github.com/phin1x/go-ipp"
)

func stageDuplexTestJob(t *testing.T, phase duplexPhase) storedDuplex {
	t.Helper()
	source := filepath.Join(t.TempDir(), "second.pdf")
	if err := os.WriteFile(source, []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	item := manualDuplexPending{PrinterID: "A", PhysicalKey: duplexTarget("A"), JobID: "41", Phase: phase, Copies: 1}
	token, _, err := stageManualDuplex(item, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	job := storedDuplex{Token: token}
	job.manualDuplexPending, err = readManualDuplexPending(job.dir())
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestDeviceDuplexRetriesBeforeCUPSPrint(t *testing.T) {
	var prints atomic.Int32
	server := testDeviceIPP(t, func(req *ipp.Request, _ string, response *ipp.Response) bool {
		if req.Operation != ipp.OperationPrintJob {
			t.Errorf("unexpected IPP operation %d", req.Operation)
			return false
		}
		prints.Add(1)
		response.JobAttributes = []ipp.Attributes{{ipp.AttributeJobID: {{Tag: ipp.TagInteger, Value: 42}}}}
		return true
	})
	cfg := deviceTestConfig(t, server.Listener.Addr().String())
	cfg.Printing.QueueWaitTimeout = "20ms"
	job := stageDuplexTestJob(t, duplexWaiting)
	queue := submitqueue.New()
	if err := queue.Acquire(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	printerSubmitQueues.Store(job.PhysicalKey, queue)
	t.Cleanup(func() { printerSubmitQueues.Delete(job.PhysicalKey) })

	router := deviceTestRouter(cfg)
	url := testDevicePath + "/A/duplex/" + job.publicID() + "/actions/continue"
	requireDeviceResult(t, deviceRequest(router, http.MethodPost, url, testDeviceKey, "continue", ""), 409, "duplex_first_side_pending")
	job.Phase = duplexReady
	if err := writeManualDuplexPending(job.dir(), job.manualDuplexPending); err != nil {
		t.Fatal(err)
	}
	requireDeviceResult(t, deviceRequest(router, http.MethodPost, url, testDeviceKey, "continue", ""), 503, "duplex_submission_unavailable")
	pending, err := readManualDuplexPending(job.dir())
	if err != nil || pending.Phase != duplexReady || pending.ActionInProgress || prints.Load() != 0 {
		t.Fatalf("pre-submit timeout did not return to ready: %+v, %v", pending, err)
	}
	queue.Release()

	// Once accepted, a device command is independent of its transport connection.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	req.Header.Set("X-Printer-Device-Key", testDeviceKey)
	req.Header.Set("Idempotency-Key", "continue")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	requireDeviceResult(t, rec, 201, `"second_job_id":"42"`)
	requireDeviceResult(t, deviceRequest(router, http.MethodPost, url, testDeviceKey, "continue", ""), 201, `"second_job_id":"42"`)
	if prints.Load() != 1 {
		t.Fatalf("unexpected CUPS print count: %d", prints.Load())
	}
}

func TestDeviceDuplexReconcilesAfterPaperOutAndCUPSUnavailable(t *testing.T) {
	const offline, missing = -1, -2
	var state atomic.Int32
	server := testDeviceIPP(t, func(req *ipp.Request, _ string, response *ipp.Response) bool {
		if req.Operation != ipp.OperationGetJobAttributes {
			t.Errorf("unexpected IPP operation %d", req.Operation)
			return false
		}
		switch current := state.Load(); current {
		case offline:
			return false
		case missing:
			response.StatusCode = ipp.StatusErrorNotFound
		default:
			response.JobAttributes = []ipp.Attributes{{
				ipp.AttributeJobState:      {{Tag: ipp.TagEnum, Value: int(current)}},
				ipp.AttributeJobPrinterURI: {{Tag: ipp.TagUri, Value: "ipp://localhost/printers/a"}},
			}}
		}
		return true
	})
	deviceTestConfig(t, server.Listener.Addr().String())
	job := stageDuplexTestJob(t, duplexWaiting)
	job.ExpiresAt = time.Now().Add(-time.Minute)
	job.PhaseSince = time.Now().Add(-time.Hour)
	if err := writeManualDuplexPending(job.dir(), job.manualDuplexPending); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		state   int32
		missing bool
	}{
		{int32(ipp.JobStateStopped), false},
		{offline, false},
		{missing, true},
		{offline, false},
		{int32(ipp.JobStateProcessing), false},
	} {
		state.Store(test.state)
		reconcileDuplexJob(context.Background(), job)
		var err error
		job.manualDuplexPending, err = readManualDuplexPending(job.dir())
		if err != nil || job.Phase != duplexWaiting || job.CUPSMissingSince.IsZero() == test.missing {
			t.Fatalf("state %d: phase=%s since=%s err=%v", test.state, job.Phase, job.CUPSMissingSince, err)
		}
	}
	state.Store(int32(ipp.JobStateCompleted))
	reconcileDuplexJob(context.Background(), job)
	if _, err := os.Stat(job.dir()); !os.IsNotExist(err) {
		t.Fatalf("expired first side finished but reservation remains: %v", err)
	}

	job = stageDuplexTestJob(t, duplexWaiting)
	job.CUPSMissingSince = time.Now().Add(-duplexMissingGrace - time.Second)
	if err := writeManualDuplexPending(job.dir(), job.manualDuplexPending); err != nil {
		t.Fatal(err)
	}
	state.Store(missing)
	reconcileDuplexJob(context.Background(), job)
	pending, err := readManualDuplexPending(job.dir())
	if err != nil || pending.Phase != duplexReview {
		t.Fatalf("confirmed missing CUPS history did not require review: %+v, %v", pending, err)
	}
}

func TestDeviceDuplexStagingPublishesOnlyOneReservation(t *testing.T) {
	deviceTestConfig(t, "127.0.0.1:1")
	item := manualDuplexPending{PrinterID: "A", PhysicalKey: duplexTarget("A"), Phase: duplexSendingFirst}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		source := filepath.Join(t.TempDir(), "second.pdf")
		if err := os.WriteFile(source, []byte("%PDF"), 0o600); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _, err := stageManualDuplex(item, source, func() error {
				return checkDuplexReservationLocked(item.PhysicalKey, true)
			})
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, errDuplexBusy) {
		t.Fatalf("wanted one reservation and one busy result, got %v and %v", first, second)
	}
	entries, err := os.ReadDir(manualDuplexStateDir())
	if err != nil || len(entries) != 1 || !manualDuplexTokenValid(entries[0].Name()) {
		t.Fatalf("expected one published job and no staging directories: %v, %v", entries, err)
	}
}

func TestManualDuplexContinueReportsUncertainPrint(t *testing.T) {
	var prints atomic.Int32
	server := testDeviceIPP(t, func(req *ipp.Request, _ string, _ *ipp.Response) bool {
		if req.Operation != ipp.OperationPrintJob {
			t.Errorf("unexpected IPP operation %d", req.Operation)
		}
		prints.Add(1)
		return false
	})
	cfg := deviceTestConfig(t, server.Listener.Addr().String())
	job := stageDuplexTestJob(t, duplexReady)
	router := deviceTestRouter(cfg)
	router.POST("/manual-duplex/:token", ContinueManualDuplexPrint)
	webURL := "/manual-duplex/" + job.Token
	requireDeviceResult(t, deviceRequest(router, http.MethodPost, webURL, "", "", ""), 503, "manual_duplex_review_required")

	values := map[string]interface{}{"action": "continue_duplex", "token": job.Token}
	reply, proceed := buildDuplexCardActionResponse(values, "", duplexContinueCardState{})
	if proceed || reply.Card != nil || reply.Toast == nil || !strings.Contains(reply.Toast.Content, "联系运维") {
		t.Fatalf("Bot did not flag the uncertain submission: %+v", reply)
	}
	if prints.Load() != 1 {
		t.Fatalf("unexpected CUPS print count: %d", prints.Load())
	}
}
