package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"goprint/config"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	ipp "github.com/phin1x/go-ipp"
)

func TestJobPollerCompletesOrphanPendingJobWhenCUPSReturnsNotFound(t *testing.T) {
	cupsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := ipp.NewRequestDecoder(bufio.NewReader(r.Body)).Decode(nil)
		if err != nil {
			t.Errorf("decode IPP request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		response := ipp.NewResponse(ipp.StatusErrorNotFound, request.RequestId)
		packet, err := response.Encode()
		if err != nil {
			t.Errorf("encode IPP response: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(packet)
	}))
	defer cupsServer.Close()

	oldCfg := getConfig()
	cfg := &config.Config{
		Printers: []config.PrinterConfig{
			{
				ID:      "queue-a",
				URI:     fmt.Sprintf("ipp://%s/printers/queue-a", cupsServer.Listener.Addr()),
				Visible: true,
			},
		},
	}
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(oldCfg) })

	var mu sync.Mutex
	updated := make(map[string]string)

	store := &bitableJobStore{
		appToken: "app",
		tableID:  "table",
		timeout:  time.Second,
		client: lark.NewClient("poller-orphan-test", "test", lark.WithHttpClient(&http.Client{
			Transport: sessionTestTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"code":0,"tenant_access_token":"fake-tenant","expire":7200}`
				switch {
				case strings.HasSuffix(r.URL.Path, "/records/search"):
					body = `{"code":0,"data":{"has_more":false,"items":[
						{"record_id":"rec_42_other","fields":{"job_id":[{"text":"42","type":"text"}],"printer_id":[{"text":"queue-b","type":"text"}],"status":[{"text":"completed","type":"text"}]}},
						{"record_id":"rec_42","fields":{"job_id":[{"text":"42","type":"text"}],"printer_id":[{"text":"queue-a","type":"text"}],"status":[{"text":"pending","type":"text"}]}}
					]}}`
				case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/records/"):
					var payload struct {
						Fields map[string]interface{} `json:"fields"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Errorf("decode bitable update: %v", err)
					}
					recID := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					mu.Lock()
					updated[recID] = fieldAsString(payload.Fields[bitableFieldStatus])
					mu.Unlock()
					body = `{"code":0,"data":{"record":{"record_id":"` + recID + `"}}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		})),
	}

	tracker := &pendingJobTracker{
		jobs:  make(map[trackedJobKey]*trackedJob),
		store: store,
		cfg:   cfg,
	}
	tracker.AddPendingJobWithStatus("42", "queue-a", "pending")
	tracker.AddPendingJobWithStatus("43", "queue-a", "pending_manual_continue")

	tracker.checkPendingJobs()

	if got := tracker.GetPendingJobCount(); got != 0 {
		t.Fatalf("pending job count = %d, want 0", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if updated["rec_42"] != "completed" {
		t.Fatalf("orphan pending job status update = %q, want completed", updated["rec_42"])
	}
	if len(updated) != 1 {
		t.Fatalf("manual duplex record should not be overwritten on CUPS not-found, updates=%v", updated)
	}
}
