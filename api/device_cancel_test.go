package api

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"

	ipp "github.com/phin1x/go-ipp"
)

func TestDevicePhysicalCancelAuthorizationAndConfirmation(t *testing.T) {
	var mu sync.Mutex
	states := map[string]int{"41": 5, "42": 3, "43": 5}
	cancelled := map[string]int{}
	lookupUnavailable := false
	server := testDeviceIPP(t, func(req *ipp.Request, _ string, response *ipp.Response) bool {
		mu.Lock()
		defer mu.Unlock()
		id := path.Base(fmt.Sprint(req.OperationAttributes[ipp.AttributeJobURI]))
		switch req.Operation {
		case ipp.OperationGetJobAttributes:
			if lookupUnavailable {
				return false
			}
			state, found := states[id]
			if !found {
				response.StatusCode = ipp.StatusErrorNotFound
				return true
			}
			target := "a"
			if id == "42" {
				target = "b"
			}
			response.JobAttributes = []ipp.Attributes{{
				ipp.AttributeJobState:      {{Tag: ipp.TagEnum, Value: state}},
				ipp.AttributeJobPrinterURI: {{Tag: ipp.TagUri, Value: "ipp://localhost/printers/" + target}},
			}}
			if cancelled[id] > 0 && state == 5 {
				response.JobAttributes[0][ipp.AttributeJobStateReason] = []ipp.Attribute{{Tag: ipp.TagKeyword, Value: "job-canceled-by-user"}}
			}
		case ipp.OperationCancelJob:
			cancelled[id]++
			return id != "43"
		default:
			t.Errorf("unexpected IPP operation %d", req.Operation)
		}
		return true
	})
	cfg := deviceTestConfig(t, server.Listener.Addr().String())
	cfg.DeviceAPI.OperatorKeySHA256 = deviceDigest("test-operator-key")
	router := deviceTestRouter(cfg)
	request := func(method, url, operator, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, nil)
		req.Header.Set("X-Printer-Device-Key", testDeviceKey)
		req.Header.Set("X-Printer-Operator-Key", operator)
		req.Header.Set("Idempotency-Key", key)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}
	const operator = "test-operator-key"
	jobA := testDevicePath + "/A/jobs/41"
	cancelA := jobA + "/actions/cancel"
	requireDeviceResult(t, request("POST", cancelA, "", "no-operator"), 403, "operator_authorization_required")
	requireDeviceResult(t, request("POST", cancelA, testDeviceKey, "device-key-only"), 403, "operator_authorization_required")
	requireDeviceResult(t, request("POST", testDevicePath+"/B/jobs/41/actions/cancel", operator, "wrong-printer"), 404, "job_not_found")
	requireDeviceResult(t, request("POST", testDevicePath+"/C/jobs/41/actions/cancel", operator, "unauthorized-printer"), 403, "printer_not_authorized")
	requireDeviceResult(t, request("POST", cancelA, operator, ""), 400, "invalid_idempotency_key")
	mu.Lock()
	lookupUnavailable = true
	mu.Unlock()
	requireDeviceResult(t, request("POST", cancelA, operator, "cancel-a"), 503, "job_status_unavailable")
	mu.Lock()
	lookupUnavailable = false
	mu.Unlock()
	requireDeviceResult(t, request("POST", cancelA, operator, "cancel-a"), 202, "cancel_requested")
	requireDeviceResult(t, request("POST", cancelA, operator, "cancel-a"), 202, "cancel_requested")
	requireDeviceResult(t, request("GET", jobA, operator, ""), 200, `"state":"processing"`)

	mu.Lock()
	states["41"] = 7
	mu.Unlock()
	requireDeviceResult(t, request("GET", jobA, operator, ""), 200, `"state":"cancelled"`)
	requireDeviceResult(t, request("POST", cancelA, operator, "cancel-a-again"), 200, `"state":"cancelled"`)

	source := filepath.Join(t.TempDir(), "second.pdf")
	if err := os.WriteFile(source, []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	manualDuplexStore.Lock()
	_, _, err := stageManualDuplexLocked(manualDuplexPending{
		PrinterID: "B", PhysicalKey: duplexTarget("B"), JobID: "42", Phase: duplexWaiting, Copies: 1,
	}, source)
	manualDuplexStore.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	requireDeviceResult(t, request("POST", testDevicePath+"/B/jobs/42/actions/cancel", operator, "duplex-b"), 409, "manual_duplex_job")
	unknown := testDevicePath + "/A/jobs/43/actions/cancel"
	requireDeviceResult(t, request("POST", unknown, operator, "unknown-a"), 503, "cancel_result_unknown")
	requireDeviceResult(t, request("POST", unknown, operator, "unknown-a"), 503, "cancel_result_unknown")
	mu.Lock()
	defer mu.Unlock()
	if cancelled["41"] != 1 || cancelled["42"] != 0 || cancelled["43"] != 1 {
		t.Fatalf("unexpected physical cancellation requests: %+v", cancelled)
	}
}
