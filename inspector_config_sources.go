package debugagent

import (
	"sort"
	"strings"
)

// M8 contract get_config_sources: where the value of every key of every
// registered configuration comes from (env, file, default, override).
// Sources are registered with RegisterConfigSources next to RegisterConfig.

func registerConfigSourcesInspector() {
	RegisterTool("get_config_sources", "Where each key of each registered config comes from (env, file, default, override), from RegisterConfigSources.", map[string]ToolParam{
		"config_name": {Type: "string", Description: "Only this config (optional)", Required: false},
	}, func(args map[string]any) (any, error) {
		configRegistryMu.RLock()
		defer configRegistryMu.RUnlock()

		name, _ := args["config_name"].(string)
		configs := map[string]any{}
		result := map[string]any{
			"count":       0,
			"configs":     configs,
			"config_name": nil,
			"hint":        "Sources are registered with debugagent.RegisterConfigSources(name, map[key]source): a source is env, file, default or override.",
			"message":     nil,
		}
		if name != "" {
			result["config_name"] = name
		}

		report := func(cfgName string) {
			entry := make(map[string]any, len(configSources[cfgName]))
			for key, src := range configSources[cfgName] {
				entry[key] = src
			}
			configs[cfgName] = entry
		}
		switch {
		case name != "" && containsConfig(name):
			report(name)
		case name != "" && registeredConfigs[name] != nil:
			result["message"] = "No sources registered for config \"" + name + "\". Call debugagent.RegisterConfigSources(\"" + name + "\", map[string]string{key: source})."
		case name != "":
			result["message"] = "No config registered with name \"" + name + "\". Call debugagent.RegisterConfig first."
		default:
			for cfgName := range configSources {
				report(cfgName)
			}
			if len(configSources) == 0 {
				result["message"] = "No config sources registered. Call debugagent.RegisterConfigSources(name, map[string]string{key: source}) next to RegisterConfig."
			}
		}
		result["count"] = len(configs)

		// go.env_overrides: what get_config_diff can derive from the
		// environment (CONFIGNAME_FIELD); an inference, not a registered source.
		scope := make([]string, 0, 1)
		if name != "" {
			scope = append(scope, name)
		} else {
			for cfgName := range registeredConfigs {
				scope = append(scope, cfgName)
			}
			sort.Strings(scope)
		}
		overrides := make([]map[string]any, 0)
		for _, cfgName := range scope {
			cfg, ok := registeredConfigs[cfgName]
			if !ok {
				continue
			}
			fields, _ := flattenConfig(cfg)
			keys := make([]string, 0, len(fields))
			for key := range fields {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				envKey := strings.ToUpper(cfgName + "_" + key)
				envKey = strings.ReplaceAll(envKey, " ", "_")
				envKey = strings.ReplaceAll(envKey, "-", "_")
				if getenv(envKey) != "" {
					overrides = append(overrides, map[string]any{"config": cfgName, "field": key, "env_key": envKey})
				}
			}
		}
		result["go"] = map[string]any{
			"env_key_derivation": "CONFIGNAME_FIELD",
			"env_overrides":      overrides,
		}
		return result, nil
	})
}

func containsConfig(name string) bool {
	_, ok := configSources[name]
	return ok
}
