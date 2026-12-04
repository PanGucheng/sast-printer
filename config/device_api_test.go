package config

import (
	"strings"
	"testing"
)

func TestDeviceConfigRequiresTwoDistinctQueues(t *testing.T) {
	base := Config{
		Printers: []PrinterConfig{
			{ID: "a", URI: "ipp://cups/printers/a"},
			{ID: "b", URI: "ipps://cups:631/printers/b"},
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
