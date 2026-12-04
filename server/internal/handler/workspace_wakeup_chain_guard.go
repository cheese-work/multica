package handler

import (
	"encoding/json"
	"fmt"
)

func validateWakeupChainGuard(raw json.RawMessage) error {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil || len(config) == 0 {
		return fmt.Errorf("wakeup_chain_guard must be an object with mode off, warn or block")
	}
	for key := range config {
		if key != "mode" && key != "threshold" {
			return fmt.Errorf("wakeup_chain_guard has unknown field %q", key)
		}
	}
	var mode string
	if err := json.Unmarshal(config["mode"], &mode); err != nil || (mode != "off" && mode != "warn" && mode != "block") {
		return fmt.Errorf("wakeup_chain_guard.mode must be off, warn or block")
	}
	if rawThreshold, ok := config["threshold"]; ok {
		var threshold int
		if err := json.Unmarshal(rawThreshold, &threshold); err != nil || threshold < 1 {
			return fmt.Errorf("wakeup_chain_guard.threshold must be a positive integer")
		}
	}
	return nil
}

func validateWakeupChainGuardSetting(value any) error {
	settings, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	value, ok = settings["wakeup_chain_guard"]
	if !ok || value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("wakeup_chain_guard is not valid JSON: %w", err)
	}
	return validateWakeupChainGuard(raw)
}
