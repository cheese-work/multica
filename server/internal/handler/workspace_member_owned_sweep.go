package handler

import "errors"

func validateMemberOwnedSweepSetting(settings any) error {
	object, ok := settings.(map[string]any)
	if !ok {
		return nil
	}
	value, present := object["member_owned_sweep"]
	if !present {
		return nil
	}
	config, ok := value.(map[string]any)
	if ok && len(config) == 1 && (config["mode"] == "on" || config["mode"] == "off") {
		return nil
	}
	return errors.New(`member_owned_sweep must be an object with mode "on" or "off"`)
}
