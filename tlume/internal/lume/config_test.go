package lume

import (
	"encoding/json"
	"net"
	"testing"
)

func TestConvertTartConfigMacOS(t *testing.T) {
	raw := []byte(`{
		"os": "darwin",
		"cpuCount": 4,
		"memorySize": 8589934592,
		"macAddress": "86:44:0f:12:49:26",
		"hardwareModel": "aHdfbW9kZWw=",
		"ecid": "ZWNpZF9kYXRh",
		"display": {"width": 1024, "height": 768}
	}`)

	out, err := ConvertTartConfig(raw, ConvertOptions{
		DiskSizeBytes:  50000000000,
		GenerateNewMAC: false,
	})
	if err != nil {
		t.Fatalf("ConvertTartConfig: %v", err)
	}

	var cfg map[string]interface{}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}

	if cfg["os"] != "macOS" {
		t.Fatalf("os = %v, want macOS", cfg["os"])
	}
	if cfg["display"] != "1024x768" {
		t.Fatalf("display = %v, want 1024x768", cfg["display"])
	}
	if cfg["macAddress"] != "86:44:0f:12:49:26" {
		t.Fatalf("macAddress = %v, want original", cfg["macAddress"])
	}
	if cfg["hardwareModel"] != "aHdfbW9kZWw=" {
		t.Fatalf("hardwareModel = %v", cfg["hardwareModel"])
	}
	if cfg["machineIdentifier"] != "ZWNpZF9kYXRh" {
		t.Fatalf("machineIdentifier = %v", cfg["machineIdentifier"])
	}
	if int64(cfg["diskSize"].(float64)) != 50000000000 {
		t.Fatalf("diskSize = %v, want 50000000000", cfg["diskSize"])
	}
}

func TestConvertTartConfigLinuxAndNewMAC(t *testing.T) {
	raw := []byte(`{
		"os": "linux",
		"cpuCount": 4,
		"memorySize": 4294967296,
		"macAddress": "ea:8f:a3:5e:09:b5",
		"display": {"width": 1280, "height": 800}
	}`)

	out, err := ConvertTartConfig(raw, ConvertOptions{
		DiskSizeBytes:  20000000000,
		GenerateNewMAC: true,
	})
	if err != nil {
		t.Fatalf("ConvertTartConfig: %v", err)
	}

	var cfg map[string]interface{}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}

	if cfg["os"] != "linux" {
		t.Fatalf("os = %v, want linux", cfg["os"])
	}
	if _, exists := cfg["hardwareModel"]; exists {
		t.Fatalf("expected hardwareModel to be omitted for Linux VM")
	}
	if _, exists := cfg["machineIdentifier"]; exists {
		t.Fatalf("expected machineIdentifier to be omitted for Linux VM")
	}

	macStr, _ := cfg["macAddress"].(string)
	hw, err := net.ParseMAC(macStr)
	if err != nil {
		t.Fatalf("invalid generated MAC %q: %v", macStr, err)
	}
	if hw[0]&0x01 != 0 {
		t.Fatalf("generated MAC %q must be unicast", macStr)
	}
	if hw[0]&0x02 == 0 {
		t.Fatalf("generated MAC %q must be locally administered", macStr)
	}
}

func TestParseDiskSize(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"85GB", 85 * 1024 * 1024 * 1024, false},
		{"100gb", 100 * 1024 * 1024 * 1024, false},
		{"2TB", 2 * 1024 * 1024 * 1024 * 1024, false},
		{"512MB", 512 * 1024 * 1024, false},
		{"50", 50 * 1024 * 1024 * 1024, false},
		{"1024B", 1024, false},
		{"not-a-size", 0, true},
	}

	for _, tc := range cases {
		got, err := ParseDiskSize(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseDiskSize(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("ParseDiskSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
