package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	ipp "github.com/phin1x/go-ipp"
	"goprint/config"
)

const testDeviceKey = "test-key"
const testDevicePath = "/api/device/v1/printers"

func deviceTestConfig(t *testing.T, address string) *config.Config {
	t.Helper()
	root := t.TempDir()
	t.Setenv("GOPRINT_MANUAL_DUPLEX_STATE_DIR", filepath.Join(root, "duplex"))
	t.Setenv("GOPRINT_DEVICE_STATE_DIR", filepath.Join(root, "device"))
	cfg := &config.Config{
		Printers: []config.PrinterConfig{
			{ID: "A", URI: "ipp://" + address + "/printers/a"},
			{ID: "B", URI: "ipp://" + address + "/printers/b"},
			{ID: "alias", URI: "ipp://" + address + "/printers/a"},
			{ID: "C", URI: "ipp://" + address + "/printers/c"},
		},
		DeviceAPI: config.DeviceAPIConfig{
			Enabled: true, DeviceID: "terminal", KeySHA256: deviceDigest(testDeviceKey),
			Printers: []config.DevicePrinter{{ID: "B", Label: "二号"}, {ID: "A", Label: "一号"}},
		},
	}
	before := getConfig()
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(before) })
	return cfg
}

func deviceTestRouter(cfg *config.Config) *gin.Engine {
	router := gin.New()
	registerDeviceRoutes(router, cfg)
	return router
}

func deviceRequest(router *gin.Engine, method, url, key, idem, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("X-Printer-Device-Key", key)
	req.Header.Set("Idempotency-Key", idem)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func requireDeviceResult(t *testing.T, rec *httptest.ResponseRecorder, want int, substring string) {
	t.Helper()
	if rec.Code != want || !strings.Contains(rec.Body.String(), substring) {
		t.Fatalf("wanted %d with %q, got %d: %s", want, substring, rec.Code, rec.Body)
	}
}

func TestDeviceAuthorizationAndQueue(t *testing.T) {
	var requested []string
	var mu sync.Mutex
	var offline bool
	server := testDeviceIPP(t, func(req *ipp.Request, path string, response *ipp.Response) bool {
		mu.Lock()
		defer mu.Unlock()
		requested = append(requested, fmt.Sprint(req.OperationAttributes[ipp.AttributePrinterURI]))
		if offline {
			return false
		}
		switch req.Operation {
		case ipp.OperationGetPrinterAttributes:
			response.PrinterAttributes = []ipp.Attributes{{
				ipp.AttributePrinterState:           {{Tag: ipp.TagEnum, Value: 5}},
				ipp.AttributePrinterIsAcceptingJobs: {{Tag: ipp.TagBoolean, Value: false}},
				ipp.AttributePrinterStateReasons:    {{Tag: ipp.TagKeyword, Value: "media-jam-error"}},
			}}
		case ipp.OperationGetJobs:
			for i := 22; i >= 1; i-- {
				job := ipp.Attributes{
					ipp.AttributeJobID:              {{Tag: ipp.TagInteger, Value: i}},
					ipp.AttributeJobName:            {{Tag: ipp.TagName, Value: fmt.Sprintf("文件%d.pdf", i)}},
					ipp.AttributeJobState:           {{Tag: ipp.TagEnum, Value: 3}},
					ipp.AttributeRequestingUserName: {{Tag: ipp.TagName, Value: "private-user"}},
				}
				if i == 1 {
					job[ipp.AttributeJobState][0].Value = 6
				}
				if i == 21 || i == 22 {
					job[ipp.AttributeJobState][0].Value = 5
					job[ipp.AttributeJobImpressionsCompleted] = []ipp.Attribute{{Tag: ipp.TagInteger, Value: 0}}
				}
				response.JobAttributes = append(response.JobAttributes, job)
			}
			response.JobAttributes = append(response.JobAttributes, ipp.Attributes{
				ipp.AttributeJobID:    {{Tag: ipp.TagInteger, Value: 23}},
				ipp.AttributeJobState: {{Tag: ipp.TagEnum, Value: 9}},
			})
		default:
			t.Errorf("unexpected IPP operation: %d", req.Operation)
		}
		return true
	})
	cfg := deviceTestConfig(t, server.Listener.Addr().String())
	router := deviceTestRouter(cfg)
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath, "bad", "", ""), 401, "invalid_device_key")
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/C/snapshot", testDeviceKey, "", ""), 403, "printer_not_authorized")
	list := deviceRequest(router, "GET", testDevicePath, testDeviceKey, "", "")
	requireDeviceResult(t, list, 200, `"default_printer_id":"B"`)
	if strings.Index(list.Body.String(), `"id":"B"`) > strings.Index(list.Body.String(), `"id":"A"`) {
		t.Fatal("printers returned out of config order")
	}
	mu.Lock()
	if len(requested) != 0 {
		t.Errorf("printer list and authorization reached IPP: %v", requested)
	}
	mu.Unlock()
	snapshot := deviceRequest(router, "GET", testDevicePath+"/A/snapshot", testDeviceKey, "", "")
	requireDeviceResult(t, snapshot, 200, `"accepting_jobs":false`)
	requireDeviceResult(t, snapshot, 200, `"reasons":["media-jam-error"]`)
	requireDeviceResult(t, snapshot, 200, `"next_after_id":20`)
	requireDeviceResult(t, snapshot, 200, `"active_count":22`)
	requireDeviceResult(t, snapshot, 200, `"current_job":{"id":21`)
	requireDeviceResult(t, snapshot, 200, `"impressions":null,"impressions_completed":0`)
	if strings.Contains(snapshot.Body.String(), "private-user") {
		t.Fatal("exposed job owner")
	}
	page := deviceRequest(router, "GET", testDevicePath+"/A/queue?after_id=21", testDeviceKey, "", "")
	requireDeviceResult(t, page, 200, `"id":22,"title":"文件22.pdf"`)
	requireDeviceResult(t, page, 200, `"next_after_id":null`)
	requireDeviceResult(t, page, 200, `"active_count":22`)
	requireDeviceResult(t, page, 200, `"current_job":{"id":21`)
	mu.Lock()
	for _, uri := range requested {
		if !strings.HasSuffix(uri, "/printers/a") {
			t.Errorf("A query reached printer URI %s", uri)
		}
	}
	offline = true
	mu.Unlock()
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/A/queue", testDeviceKey, "", ""), 503, `"available":false`)
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/A/queue", testDeviceKey, "", ""), 503, `"active_count":null`)
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/A/snapshot", testDeviceKey, "", ""), 200, `"accepting_jobs":null`)
	disabled := *cfg
	disabled.DeviceAPI.Enabled = false
	requireDeviceResult(t, deviceRequest(deviceTestRouter(&disabled), "GET", testDevicePath, testDeviceKey, "", ""), 404, "")
}

func testDeviceIPP(t *testing.T, handle func(*ipp.Request, string, *ipp.Response) bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := ipp.NewRequestDecoder(bufio.NewReader(r.Body)).Decode(io.Discard)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		response := ipp.NewResponse(ipp.StatusOk, req.RequestId)
		if !handle(req, r.URL.Path, response) {
			w.WriteHeader(503)
			return
		}
		packet, err := response.Encode()
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(packet)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDeviceDuplexIsolationAndReplay(t *testing.T) {
	var mu sync.Mutex
	prints := make(map[string]int)
	firstStates := map[string]int{"a": 5, "b": 9}
	firstAReachedCUPS := make(chan struct{})
	releaseFirstA := make(chan struct{})
	var unblock sync.Once
	rejectNextA := false
	server := testDeviceIPP(t, func(req *ipp.Request, path string, response *ipp.Response) bool {
		switch req.Operation {
		case ipp.OperationPrintJob:
			mu.Lock()
			prints[path]++
			count := prints[path]
			rejected := path == "/printers/a" && rejectNextA
			mu.Unlock()
			if path == "/printers/a" && count == 1 {
				close(firstAReachedCUPS)
				<-releaseFirstA
			}
			if rejected {
				return false
			}
			jobID := 100 + count
			if path == "/printers/b" {
				jobID += 100
			}
			response.JobAttributes = []ipp.Attributes{{ipp.AttributeJobID: {{Tag: ipp.TagInteger, Value: jobID}}}}
		case ipp.OperationGetJobAttributes:
			target := "a"
			if strings.Contains(path, "/20") {
				target = "b"
			}
			mu.Lock()
			state := firstStates[target]
			mu.Unlock()
			response.JobAttributes = []ipp.Attributes{{
				ipp.AttributeJobState:      {{Tag: ipp.TagEnum, Value: state}},
				ipp.AttributeJobPrinterURI: {{Tag: ipp.TagUri, Value: "ipp://localhost/printers/" + target}},
			}}
		default:
			t.Errorf("unexpected IPP operation %d", req.Operation)
		}
		return true
	})
	defer unblock.Do(func() { close(releaseFirstA) })
	cfg := deviceTestConfig(t, server.Listener.Addr().String())
	dir := t.TempDir()
	first := filepath.Join(dir, "first.pdf")
	if err := os.WriteFile(first, []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	submit := func(id string) (string, error) {
		printer, err := resolvePrinter(id)
		if err != nil {
			return "", err
		}
		client, name, err := newCupsClientForPrinter(printer)
		if err != nil {
			return "", err
		}
		second := filepath.Join(t.TempDir(), "second.pdf")
		if err := os.WriteFile(second, []byte("%PDF"), 0o600); err != nil {
			return "", err
		}
		_, token, _, err := submitManualDuplex(context.Background(), client, name, id, first, second, "原稿.pdf", "", 2)
		return token, err
	}
	type submission struct {
		token string
		err   error
	}
	runSubmit := func(id string) <-chan submission {
		result := make(chan submission, 1)
		go func() {
			token, err := submit(id)
			result <- submission{token, err}
		}()
		return result
	}
	awaitSubmit := func(result <-chan submission) string {
		t.Helper()
		select {
		case outcome := <-result:
			if outcome.err != nil {
				t.Fatal(outcome.err)
			}
			return outcome.token
		case <-time.After(5 * time.Second):
			t.Fatal("submission stalled")
			return ""
		}
	}
	firstA := runSubmit("A")
	select {
	case <-firstAReachedCUPS:
	case <-time.After(5 * time.Second):
		t.Fatal("printer A never reached CUPS")
	}
	if _, err := submit("alias"); err != errDuplexBusy {
		t.Fatalf("same physical queue did not return busy: %v", err)
	}
	b := awaitSubmit(runSubmit("B"))
	unblock.Do(func() { close(releaseFirstA) })
	a := awaitSubmit(firstA)
	reconcileDeviceDuplex(context.Background())
	router := deviceTestRouter(cfg)
	aID, bID := (storedDuplex{Token: a}).publicID(), (storedDuplex{Token: b}).publicID()
	aURL := testDevicePath + "/A/duplex/" + aID + "/actions/continue"
	bURL := testDevicePath + "/B/duplex/" + bID + "/actions/continue"
	requireDeviceResult(t, deviceRequest(router, "POST", aURL, testDeviceKey, "wait-a", ""), 409, "duplex_first_side_pending")
	router.POST("/manual-duplex/:token", ContinueManualDuplexPrint)
	requireDeviceResult(t, deviceRequest(router, "POST", "/manual-duplex/"+a, "", "", ""), 409, "duplex_first_side_pending")
	values := map[string]interface{}{"action": "continue_duplex", "token": a}
	reply, proceed := buildDuplexCardActionResponse(values, "", duplexContinueCardState{})
	if proceed || reply.Card != nil || reply.Toast == nil || !strings.Contains(reply.Toast.Content, "第一面尚未打印完成") {
		t.Fatalf("Bot allowed or disabled a pending continue action: %+v", reply)
	}
	requireDeviceResult(t, deviceRequest(router, "POST", strings.Replace(bURL, "/B/", "/A/", 1), testDeviceKey, "wrong-printer", ""), 404, "duplex_job_not_found")
	summaries := deviceDuplexSummaries(cfg.DeviceAPI.Printers)
	if summaries["A"].PendingFlip || !summaries["B"].PendingFlip {
		t.Fatalf("unexpected duplex state: %+v", summaries)
	}
	continued := deviceRequest(router, "POST", bURL, testDeviceKey, "continue-b", "")
	requireDeviceResult(t, continued, 201, `"printer_id":"B"`)
	replayed := deviceRequest(deviceTestRouter(cfg), "POST", bURL, testDeviceKey, "continue-b", "")
	if continued.Body.String() != replayed.Body.String() || replayed.Code != 201 {
		t.Fatalf("unexpected replay: %d %s", replayed.Code, replayed.Body)
	}
	requireDeviceResult(t, deviceRequest(router, "POST", aURL, testDeviceKey, "continue-b", ""), 409, "idempotency_key_reused")
	if _, err := submit("B"); err != errDuplexBusy {
		t.Fatalf("B made available while second side was still queued: %v", err)
	}
	manualDuplexStore.Lock()
	stateDir := filepath.Join(manualDuplexStateDir(), a)
	item, err := readManualDuplexPending(stateDir)
	if err == nil {
		item.ExpiresAt = time.Now().Add(time.Minute)
		err = writeManualDuplexPending(stateDir, item)
	}
	manualDuplexStore.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	extendURL := strings.TrimSuffix(aURL, "continue") + "extend"
	requireDeviceResult(t, deviceRequest(router, "POST", extendURL, testDeviceKey, "extend-a", ""), 200, `"expires_at"`)
	cancelURL := strings.TrimSuffix(aURL, "continue") + "cancel"
	requireDeviceResult(t, deviceRequest(router, "POST", cancelURL, testDeviceKey, "cancel-a", ""), 200, `"state":"cancelled"`)
	if _, err := submit("A"); err != errDuplexBusy {
		t.Fatalf("A released before the first side stopped: %v", err)
	}
	mu.Lock()
	firstStates["a"] = 9
	mu.Unlock()
	reconcileDeviceDuplex(context.Background())
	if got := deviceDuplexSummaries(cfg.DeviceAPI.Printers)["A"].State; got != "none" {
		t.Fatalf("completed cancelled job still occupying printer A: %s", got)
	}
	mu.Lock()
	rejectNextA = true
	mu.Unlock()
	if _, err := submit("A"); err != errDuplexReview {
		t.Fatalf("unconfirmed CUPS submission returned %v", err)
	}
	if _, err := submit("alias"); err != errDuplexBusy {
		t.Fatalf("printer A was released after an unconfirmed CUPS submission: %v", err)
	}
	summaries = deviceDuplexSummaries(cfg.DeviceAPI.Printers)
	if summaries["A"].State != "review" || summaries["B"].State != "none" {
		t.Fatalf("CUPS failure on A affected B: %+v", summaries)
	}
	mu.Lock()
	countA, countB := prints["/printers/a"], prints["/printers/b"]
	mu.Unlock()
	if countA != 2 || countB != 2 {
		t.Fatalf("unexpected submissions: A=%d, B=%d", countA, countB)
	}
}

func TestDeviceReportSurvivesNotificationFailure(t *testing.T) {
	cfg := deviceTestConfig(t, "127.0.0.1:1")
	cfg.Bot.Enabled = true
	cfg.DeviceAPI.ReportChatID = "test-chat"
	input := deviceReportInput{Category: "paper_jam"}
	called := 0
	status, got := createDeviceReport(context.Background(), cfg, "B", "test-operation", input,
		func(_ context.Context, _ *config.Config, report deviceReport) string {
			called++
			var saved deviceReport
			if err := readDeviceState(reportFile(report.ID), &saved); err != nil || saved.Notification != "sending" {
				t.Fatalf("report not persisted before message: %+v, %v", saved, err)
			}
			return "failed"
		})
	report := got.(deviceReport)
	if called != 1 || status != 201 || report.Notification != "failed" || report.Status.Available {
		t.Fatalf("unexpected report: %+v", report)
	}
	router := deviceTestRouter(cfg)
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/B/reports/"+report.ID, testDeviceKey, "", ""), 200, `"notification_status":"failed"`)
	requireDeviceResult(t, deviceRequest(router, "GET", testDevicePath+"/A/reports/"+report.ID, testDeviceKey, "", ""), 404, "report_not_found")

	cfgNoBot := *cfg
	cfgNoBot.Bot.Enabled = false
	router = deviceTestRouter(&cfgNoBot)
	url := testDevicePath + "/A/reports"
	first := deviceRequest(router, "POST", url, testDeviceKey, "same-report", `{"category":"paper_out"}`)
	requireDeviceResult(t, first, 201, `"notification_status":"not_configured"`)
	again := deviceRequest(router, "POST", url, testDeviceKey, "same-report", `{ "category" : "paper_out" }`)
	if again.Code != 201 || first.Body.String() != again.Body.String() {
		t.Fatalf("unexpected report replay: %d %s", again.Code, again.Body)
	}
	requireDeviceResult(t, deviceRequest(router, "POST", url, testDeviceKey, "same-report", `{"category":"other"}`), 409, "idempotency_key_reused")
}

func TestDeviceDuplexRestartAndTimeout(t *testing.T) {
	cfg := deviceTestConfig(t, "127.0.0.1:1")
	source := filepath.Join(t.TempDir(), "second.pdf")
	makeJob := func(id string, phase duplexPhase, expires time.Time) string {
		t.Helper()
		if err := os.WriteFile(source, []byte("%PDF"), 0o600); err != nil {
			t.Fatal(err)
		}
		item := manualDuplexPending{PrinterID: id, PhysicalKey: duplexTarget(id), Phase: phase}
		token, _, err := stageManualDuplex(item, source, nil)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(manualDuplexStateDir(), token)
		item, err = readManualDuplexPending(dir)
		if err != nil {
			t.Fatal(err)
		}
		item.ExpiresAt = expires
		if err := writeManualDuplexPending(dir, item); err != nil {
			t.Fatal(err)
		}
		return token
	}
	stuck := makeJob("A", duplexSendingSecond, time.Now().Add(time.Hour))
	makeJob("B", duplexReady, time.Now().Add(-time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := InitDeviceDuplex(ctx); err != nil {
		t.Fatal(err)
	}
	reconcileDeviceDuplex(ctx)
	router := deviceTestRouter(cfg)
	list := deviceRequest(router, "GET", testDevicePath, testDeviceKey, "", "")
	var result struct {
		Printers []struct {
			ID     string
			Duplex deviceDuplexSummary
		}
	}
	if err := json.Unmarshal(list.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Printers) != 2 || result.Printers[0].Duplex.State != "none" || result.Printers[1].Duplex.State != "review" {
		t.Fatalf("unexpected recovered states: %s", list.Body)
	}
	if err := ResolveDeviceDuplex("B", (storedDuplex{Token: stuck}).publicID()); err == nil {
		t.Fatal("resolved review job on wrong printer")
	}
	lock, err := LockManualDuplexStore()
	if err != nil {
		t.Fatal(err)
	}
	err = ResolveDeviceDuplex("A", (storedDuplex{Token: stuck}).publicID())
	_ = lock.Close()
	if err == nil || !strings.Contains(err.Error(), "cannot lock manual duplex state directory") {
		t.Fatalf("offline resolver opened in-use state: %v", err)
	}
	if err := ResolveDeviceDuplex("A", (storedDuplex{Token: stuck}).publicID()); err != nil {
		t.Fatal(err)
	}
}

func TestDeviceRateLimitIsolatedFromSharedIP(t *testing.T) {
	cfg := deviceTestConfig(t, "127.0.0.1:1")
	cfg.Server.RateLimitQPS = 1
	cfg.DeviceAPI.Printers = cfg.DeviceAPI.Printers[:1]
	router := deviceTestRouter(cfg)
	router.Use(IPRateLimit())
	router.GET("/web", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	request := func(addr, path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = addr + ":1234"
		req.Header.Set("X-Printer-Device-Key", key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	ip := "192.0.2.10"
	requireDeviceResult(t, request(ip, "/web", ""), 204, "")
	requireDeviceResult(t, request(ip, testDevicePath, "bad"), 429, "too many requests")
	for i := 0; i < deviceMaxQPS; i++ {
		requireDeviceResult(t, request(ip, testDevicePath, testDeviceKey), 200, `"default_printer_id":"B"`)
	}
	limited := request("192.0.2.11", testDevicePath, testDeviceKey)
	requireDeviceResult(t, limited, 429, "rate_limited")
	if limited.Header().Get("Retry-After") != "10" {
		t.Fatal("missing Retry-After")
	}
	requireDeviceResult(t, request("192.0.2.11", "/web", ""), 204, "")
}

func TestDeviceReportRetriesPreWriteFailure(t *testing.T) {
	cfg := deviceTestConfig(t, "127.0.0.1:1")
	router := deviceTestRouter(cfg)
	reports := filepath.Join(deviceStateDir(), "reports")
	if err := os.MkdirAll(deviceStateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reports, nil, 0600); err != nil {
		t.Fatal(err)
	}
	url := testDevicePath + "/B/reports"
	retry := func() *httptest.ResponseRecorder {
		return deviceRequest(router, "POST", url, testDeviceKey, "retry", `{"category":"other"}`)
	}
	requireDeviceResult(t, retry(), 503, "device_store_unavailable")
	if err := os.Remove(reports); err != nil {
		t.Fatal(err)
	}
	requireDeviceResult(t, retry(), 201, "not_configured")
	requireDeviceResult(t, retry(), 201, "not_configured")
}

func TestDeviceReportRecoveryBackfillsFinalResponse(t *testing.T) {
	cfg := deviceTestConfig(t, "127.0.0.1:1")
	router := deviceTestRouter(cfg)
	idem := "interrupted"
	url := testDevicePath + "/B/reports"
	body := `{"category":"other"}`
	operationID := deviceDigest(cfg.DeviceAPI.DeviceID + "\x00" + idem)
	filename := filepath.Join(deviceStateDir(), "operations", operationID+".json")
	fingerprint := deviceDigest("POST\x00" + url + "\x00" + body)
	if err := writeDeviceState(filename, deviceOperation{Fingerprint: fingerprint}); err != nil {
		t.Fatal(err)
	}
	report := deviceReport{ID: deviceReportID(operationID), PrinterID: "B", DeviceID: cfg.DeviceAPI.DeviceID,
		Category: "other", ObservedAt: time.Now(), Notification: "sending"}
	if err := writeDeviceState(reportFile(report.ID), report); err != nil {
		t.Fatal(err)
	}
	retry := func() *httptest.ResponseRecorder {
		return deviceRequest(router, "POST", url, testDeviceKey, idem, body)
	}
	requireDeviceResult(t, retry(), 201, `"notification_status":"unknown"`)
	var operation deviceOperation
	if err := readDeviceState(filename, &operation); err != nil || operation.Status != 201 || !strings.Contains(string(operation.Body), `"notification_status":"unknown"`) {
		t.Fatalf("operation not recovered: %+v %v", operation, err)
	}
	report.Notification = "unknown"
	expired := time.Now().Add(-deviceOperationRetention - time.Hour)
	if err := os.Chtimes(filename, expired, expired); err != nil {
		t.Fatal(err)
	}
	sweepDeviceState(context.Background(), time.Now())
	if _, err := os.Stat(filename); !os.IsNotExist(err) {
		t.Fatalf("expired operation not pruned: %v", err)
	}
	requireDeviceResult(t, deviceRequest(router, "POST", url, testDeviceKey, idem, `{"category":"paper_out"}`), 409, "idempotency_key_reused")
	reply := retry()
	requireDeviceResult(t, reply, 201, report.ID)
	var returned deviceReport
	if err := json.Unmarshal(reply.Body.Bytes(), &returned); err != nil || !returned.ObservedAt.Equal(report.ObservedAt) {
		t.Fatalf("recovery changed original report: %+v %v", returned, err)
	}
}
