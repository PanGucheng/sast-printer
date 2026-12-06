package config

import (
	"strings"
	"testing"
)

func TestDeviceConfigRequiresDistinctQueues(t *testing.T) {
	base := Config{
		Printers: []PrinterConfig{
			{ID: "a", URI: "ipp://cups/printers/a"},
			{ID: "b", URI: "ipps://cups:631/printers/b"},
			{ID: "c", URI: "ipp://cups/printers/c"},
			{ID: "alias-a", URI: "ipps://CUPS:631/printers/a"},
		},
		DeviceAPI: DeviceAPIConfig{
			Enabled: true, DeviceID: "screen", KeySHA256: strings.Repeat("a", 64),
			Printers: []DevicePrinter{{ID: "b", Label: "二号"}, {ID: "a", Label: "一号"}},
		},
	}
	if err := base.validateDeviceAPI(); err != nil {
		t.Fatal(err)
	}
	sharedKey := base
	sharedKey.DeviceAPI.OperatorKeySHA256 = strings.ToUpper(base.DeviceAPI.KeySHA256)
	if err := sharedKey.validateDeviceAPI(); err == nil {
		t.Fatal("accepted the device key as an operator key")
	}
	for _, count := range []int{0, 1, 3} {
		cfg := base
		cfg.DeviceAPI.Printers = append(append([]DevicePrinter(nil), base.DeviceAPI.Printers...), DevicePrinter{ID: "c", Label: "C"})[:count]
		if err := cfg.validateDeviceAPI(); (err != nil) != (count == 0) {
			t.Errorf("unexpected validation for %d printers: %v", count, err)
		}
	}
	for _, id := range []string{"missing", "a", "alias-a"} {
		invalid := base
		invalid.DeviceAPI.Printers = []DevicePrinter{{ID: "a", Label: "一号"}, {ID: id, Label: "二号"}}
		if err := invalid.validateDeviceAPI(); err == nil {
			t.Errorf("accepted printer %q", id)
		}
	}
	base.DeviceAPI.KeySHA256 = "invalid"
	if err := base.validateDeviceAPI(); err == nil {
		t.Fatal("accepted invalid key digest")
	}
	base.DeviceAPI.Enabled = false
	if err := base.validateDeviceAPI(); err != nil {
		t.Fatalf("disabled device API rejected legacy config: %v", err)
	}
}
