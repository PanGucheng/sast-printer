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
var deviceRequestKey = regexp.MustCompile("^[A-Za-z0-9_.:-]{1,128}$")

type deviceOperation struct {
	Fingerprint string          `json:"fingerprint"`
	Status      int             `json:"status,omitempty"`
	Body        json.RawMessage `json:"body,omitempty"`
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

func beginDeviceOperation(filename, fingerprint string) (deviceOperation, bool, error) {
	deviceStateMu.Lock()
	defer deviceStateMu.Unlock()
	var record deviceOperation
	err := readDeviceState(filename, &record)
	if err == nil {
		return record, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return record, false, err
	}
	record.Fingerprint = fingerprint
	err = writeDeviceState(filename, record)
	return record, err == nil, err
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
	record, created, err := beginDeviceOperation(filename, fingerprint)
	if err != nil {
		deviceStoreError(c, err)
		return
	}
	if record.Fingerprint != fingerprint {
		deviceError(c, http.StatusConflict, "idempotency_key_reused")
		return
	}
	if !created {
		if record.Status == 0 {
			if recoverResult != nil {
				status, response := recoverResult(id)
				c.JSON(status, response)
				return
			}
			deviceError(c, http.StatusConflict, "operation_in_progress_or_unknown")
			return
		}
		c.Data(record.Status, "application/json", record.Body)
		return
	}
	status, response := run(id)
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
