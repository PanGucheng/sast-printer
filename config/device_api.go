package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

type DeviceAPIConfig struct {
	Enabled           bool            `yaml:"enabled"`
	DeviceID          string          `yaml:"device_id"`
	KeySHA256         string          `yaml:"key_sha256"`
	OperatorKeySHA256 string          `yaml:"operator_key_sha256"`
	Printers          []DevicePrinter `yaml:"printers"`
	ReportChatID      string          `yaml:"report_chat_id"`
}

type DevicePrinter struct {
	ID    string `yaml:"id" json:"id"`
	Label string `yaml:"label" json:"label"`
}

var deviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,63}$`)

func (cfg *Config) validateDeviceAPI() error {
	d := cfg.DeviceAPI
	if !d.Enabled {
		return nil
	}
	if !deviceIDPattern.MatchString(d.DeviceID) {
		return fmt.Errorf("device_api.device_id must be 1–64 ASCII letters, digits, underscores, dots or hyphens")
	}
	key, err := hex.DecodeString(d.KeySHA256)
	if err != nil || len(key) != sha256.Size {
		return fmt.Errorf("device_api.key_sha256 must be a hex SHA-256 digest")
	}
	if d.OperatorKeySHA256 != "" {
		operator, err := hex.DecodeString(d.OperatorKeySHA256)
		if err != nil || len(operator) != sha256.Size || bytes.Equal(operator, key) {
			return fmt.Errorf("device_api.operator_key_sha256 must be a distinct hex SHA-256 digest")
		}
	}
	if len(d.Printers) == 0 {
		return fmt.Errorf("device_api.printers must contain at least one printer")
	}
	ids := make(map[string]bool)
	targets := make(map[string]bool)
	for _, p := range d.Printers {
		printer, exists := cfg.GetPrinterByID(p.ID)
		if !exists || !deviceIDPattern.MatchString(p.ID) || strings.TrimSpace(p.Label) == "" || len(p.Label) > 96 {
			return fmt.Errorf("invalid device_api printer ID or label: %q", p.ID)
		}
		if ids[p.ID] {
			return fmt.Errorf("duplicate device_api printer ID %q", p.ID)
		}
		ids[p.ID] = true
		u, err := url.Parse(printer.URI)
		if err != nil {
			return fmt.Errorf("invalid device_api printer URI for %q: %w", p.ID, err)
		}
		port := u.Port()
		if port == "" {
			port = "631"
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) < 2 || parts[0] != "printers" || parts[1] == "" || u.Hostname() == "" {
			return fmt.Errorf("invalid device_api printer URI for %q", p.ID)
		}
		target := strings.ToLower(u.Hostname() + ":" + port + "/" + parts[1])
		if targets[target] {
			return fmt.Errorf("device_api printer %q shares a CUPS queue with another authorized printer", p.ID)
		}
		targets[target] = true
	}
	return nil
}
