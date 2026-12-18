package lume

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const DefaultLocalDiskSize = "85GB"

// ConvertOptions controls how a Tart config.json is converted to Lume format.
type ConvertOptions struct {
	// DiskSizeBytes sets the Lume diskSize field in bytes.
	DiskSizeBytes int64
	// GenerateNewMAC replaces the source MAC address with a fresh random
	// locally-administered unicast MAC address (recommended when cloning
	// remote images so multiple clones do not collide on the network).
	GenerateNewMAC bool
}

// ConvertTartConfig transforms raw Tart config.json bytes into Lume's config.json format.
func ConvertTartConfig(tartJSON []byte, opts ConvertOptions) ([]byte, error) {
	var tartConfig map[string]interface{}
	if err := json.Unmarshal(tartJSON, &tartConfig); err != nil {
		return nil, fmt.Errorf("parsing Tart config: %w", err)
	}

	osValue := tartConfig["os"]
	if osValue == "darwin" {
		osValue = "macOS"
	}

	displayStr := "1024x768"
	if display, ok := tartConfig["display"].(map[string]interface{}); ok {
		w, wOK := display["width"].(float64)
		h, hOK := display["height"].(float64)
		if wOK && hOK && w > 0 && h > 0 {
			displayStr = fmt.Sprintf("%.0fx%.0f", w, h)
		}
	}

	var macAddress interface{} = tartConfig["macAddress"]
	if opts.GenerateNewMAC || macAddress == nil || macAddress == "" {
		mac, err := RandomMACAddress()
		if err != nil {
			return nil, fmt.Errorf("generating MAC address: %w", err)
		}
		macAddress = mac
	}

	lumeConfig := map[string]interface{}{
		"os":         osValue,
		"cpuCount":   tartConfig["cpuCount"],
		"macAddress": macAddress,
		"memorySize": tartConfig["memorySize"],
		"display":    displayStr,
		"diskSize":   opts.DiskSizeBytes,
	}

	if hw, ok := tartConfig["hardwareModel"]; ok && hw != nil && hw != "" {
		lumeConfig["hardwareModel"] = hw
	}
	if ecid, ok := tartConfig["ecid"]; ok && ecid != nil && ecid != "" {
		lumeConfig["machineIdentifier"] = ecid
	}

	out, err := json.MarshalIndent(lumeConfig, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding Lume config: %w", err)
	}
	return out, nil
}

// RandomMACAddress generates a random locally-administered unicast MAC address
// matching Apple's Virtualization.framework format (lowercase colon-separated).
func RandomMACAddress() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	// Clear multicast bit (bit 0) and set locally-administered bit (bit 1).
	b[0] = (b[0] & 0xfe) | 0x02
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5]), nil
}

var diskSizeRE = regexp.MustCompile(`^(\d+(?:\.\d+)?)([KMGT]?B)?$`)

// ParseDiskSize parses a disk size string like "100GB" or "2TB" into bytes.
// If no unit suffix is given, GB is assumed.
func ParseDiskSize(sizeStr string) (int64, error) {
	matches := diskSizeRE.FindStringSubmatch(strings.TrimSpace(strings.ToUpper(sizeStr)))
	if matches == nil {
		return 0, fmt.Errorf("invalid disk size format: %s (examples of valid formats: 100GB, 2TB, 500)", sizeStr)
	}

	value, err := strconv.ParseFloat(matches[1], 64)
	if err != nil {
		return 0, err
	}

	var multiplier float64 = 1024 * 1024 * 1024
	if len(matches) > 2 && matches[2] != "" {
		switch matches[2] {
		case "B":
			multiplier = 1
		case "KB":
			multiplier = 1024
		case "MB":
			multiplier = 1024 * 1024
		case "GB":
			multiplier = 1024 * 1024 * 1024
		case "TB":
			multiplier = 1024 * 1024 * 1024 * 1024
		}
	}

	return int64(value * multiplier), nil
}
