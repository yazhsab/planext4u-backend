package main

import "fmt"

func erasureRegistryEnabled(lookup func(string) (string, bool)) (bool, error) {
	value, _ := lookup("DATA_ERASURE_REGISTRY_ENABLED")
	switch value {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("DATA_ERASURE_REGISTRY_ENABLED must be true or false")
	}
}

func notificationPreferenceErasureEnabled(lookup func(string) (string, bool), registryEnabled bool) (bool, error) {
	return erasureActionEnabled(lookup, registryEnabled, "DATA_ERASURE_NOTIFICATION_PREFERENCES_ENABLED")
}

func erasureActionEnabled(lookup func(string) (string, bool), registryEnabled bool, flag string) (bool, error) {
	value, _ := lookup(flag)
	switch value {
	case "", "false":
		return false, nil
	case "true":
		if registryEnabled {
			return true, nil
		}
	}
	return false, fmt.Errorf("%s requires true or false and the enabled registry", flag)
}
