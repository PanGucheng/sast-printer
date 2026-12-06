package api

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"goprint/config"
)

const (
	deviceOperationRetention = 30 * 24 * time.Hour
	deviceReportRetention    = 90 * 24 * time.Hour
)

func StartDeviceStateCleanup(ctx context.Context, cfg *config.Config) {
	if !cfg.DeviceAPI.Enabled {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			sweepDeviceState(ctx, time.Now())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func sweepDeviceState(ctx context.Context, now time.Time) {
	for _, retention := range []struct {
		directory string
		age       time.Duration
	}{
		{"reports", deviceReportRetention},
		{"operations", deviceOperationRetention},
	} {
		dir := filepath.Join(deviceStateDir(), retention.directory)
		if err := pruneDeviceState(ctx, dir, now.Add(-retention.age)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("[device-api] clean %s: %v", retention.directory, err)
		}
	}
}

func pruneDeviceState(ctx context.Context, directory string, cutoff time.Time) error {
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	for ctx.Err() == nil {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".json" {
				pruneDeviceStateFile(filepath.Join(directory, entry.Name()), cutoff)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func pruneDeviceStateFile(filename string, cutoff time.Time) {
	deviceStateMu.Lock()
	defer deviceStateMu.Unlock()
	if activeDeviceOperations[filename] || activeDeviceReports[filename] {
		return
	}
	info, err := os.Lstat(filename)
	if err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
		err = os.Remove(filename)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[device-api] remove expired state: %v", err)
	}
}
