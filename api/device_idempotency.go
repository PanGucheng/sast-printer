package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

var deviceStateMu sync.Mutex
var activeDeviceOperations = make(map[string]bool)
var deviceRequestKey = regexp.MustCompile("^[A-Za-z0-9_.:-]{1,128}$")

// A retryable result is only used before an operation can have any side effect.
type retryableDeviceResponse struct{ body any }

type deviceOperation struct {
	Fingerprint string          `json:"fingerprint"`
	Status      int             `json:"status,omitempty"`
	Body        json.RawMessage `json:"body,omitempty"`
	Retryable   bool            `json:"retryable,omitempty"`
}

func deviceStateDir() string {
	if dir := strings.TrimSpace(os.Getenv("GOPRINT_DEVICE_STATE_DIR")); dir != "" {
		return dir
	}
	return filepath.Join(filepath.Dir(manualDuplexStateDir()), "device-api")
}

func deviceDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func readDeviceState(filename string, state any) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, state)
}

func writeDeviceState(filename string, state any) error {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(state)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filename)
}

func beginDeviceOperation(filename, fingerprint string, hasRecovery bool) (deviceOperation, bool, bool, error) {
	deviceStateMu.Lock()
	defer deviceStateMu.Unlock()
	var record deviceOperation
	err := readDeviceState(filename, &record)
	created := errors.Is(err, os.ErrNotExist)
	if created {
		record.Fingerprint = fingerprint
		if err := writeDeviceState(filename, record); err != nil {
			return record, false, false, err
		}
	} else if err != nil {
		return record, false, false, err
	}
	// Earlier versions saved report pre-write failures as a terminal 503.
	var legacy struct{ Error string }
	legacyFailure := hasRecovery && record.Status == http.StatusServiceUnavailable &&
		json.Unmarshal(record.Body, &legacy) == nil && legacy.Error == "device_store_unavailable"
	canRun := created || record.Retryable || legacyFailure || (hasRecovery && record.Status == 0)
	if activeDeviceOperations[filename] || record.Fingerprint != fingerprint || !canRun {
		return record, created, false, nil
	}
	if record.Retryable {
		// Remove the retry permission before any new attempt may cause a side effect.
		record.Retryable = false
		if err := writeDeviceState(filename, record); err != nil {
			return record, false, false, err
		}
	}
	activeDeviceOperations[filename] = true
	return record, created, true, nil
}

func withDeviceOperation(c *gin.Context, deviceID string, body []byte, run func(operationID string) (int, any), recoverResult func(operationID string) (int, any)) {
	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !deviceRequestKey.MatchString(keys[0]) {
		deviceError(c, http.StatusBadRequest, "invalid_idempotency_key")
		return
	}
	id := deviceDigest(deviceID + "\x00" + keys[0])
	filename := filepath.Join(deviceStateDir(), "operations", id+".json")
	fingerprint := deviceDigest(c.Request.Method + "\x00" + c.Request.URL.EscapedPath() + "\x00" + string(body))
	record, created, owned, err := beginDeviceOperation(filename, fingerprint, recoverResult != nil)
	if err != nil {
		deviceStoreError(c, err)
		return
	}
	if record.Fingerprint != fingerprint {
		deviceError(c, http.StatusConflict, "idempotency_key_reused")
		return
	}
	if !owned {
		if record.Status == 0 {
			deviceError(c, http.StatusConflict, "operation_in_progress_or_unknown")
			return
		}
		c.Data(record.Status, "application/json", record.Body)
		return
	}
	defer func() {
		deviceStateMu.Lock()
		delete(activeDeviceOperations, filename)
		deviceStateMu.Unlock()
	}()

	var status int
	var response any
	if recoverResult != nil {
		// Recovery can also find a retained report after its operation record expired.
		status, response = recoverResult(id)
		if status != 0 && status != http.StatusCreated {
			if created && status == http.StatusConflict {
				deviceStateMu.Lock()
				err := os.Remove(filename)
				deviceStateMu.Unlock()
				if err != nil {
					deviceStoreError(c, err)
					return
				}
			}
			c.JSON(status, response)
			return
		}
	}
	if status == 0 {
		status, response = run(id)
	}
	if retry, ok := response.(retryableDeviceResponse); ok {
		// Report recovery can prove that no write occurred even after a restart.
		// Other callers need a durable retry marker before accepting another attempt.
		if recoverResult == nil {
			record.Status, record.Body, record.Retryable = 0, nil, true
			deviceStateMu.Lock()
			err = writeDeviceState(filename, record)
			deviceStateMu.Unlock()
			if err != nil {
				deviceStoreError(c, err)
				return
			}
		}
		c.JSON(status, retry.body)
		return
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		deviceStoreError(c, err)
		return
	}
	record.Status, record.Body = status, encoded
	deviceStateMu.Lock()
	err = writeDeviceState(filename, record)
	deviceStateMu.Unlock()
	if err != nil {
		deviceStoreError(c, err)
		return
	}
	c.Data(status, "application/json", encoded)
}

func deviceStoreError(c *gin.Context, err error) {
	log.Printf("[device-api] state store: %v", err)
	deviceError(c, http.StatusServiceUnavailable, "device_store_unavailable")
}

func decodeDeviceJSON(c *gin.Context, dest any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		deviceError(c, http.StatusBadRequest, "invalid_body")
		return false
	}
	return true
}
