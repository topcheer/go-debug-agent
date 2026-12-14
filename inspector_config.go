package debugagent

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"sync"
)

// ─── Config registry ────────────────────────────────────────────────────────

var (
	registeredConfigs = map[string]any{}
	// configSources holds the registered provenance of each key of a
	// registered config (M8 contract get_config_sources): env, file, default,
	// override. Only configs listed here have a source to report.
	configSources    = map[string]map[string]string{}
	configRegistryMu sync.RWMutex
)

// RegisterConfig registers a configuration struct/value for inspection.
// The debug agent will expose all fields and automatically mask sensitive keys.
func RegisterConfig(name string, config any) {
	configRegistryMu.Lock()
	defer configRegistryMu.Unlock()
	registeredConfigs[name] = config
}

// RegisterConfigSources records where the value of each key of a registered
// configuration comes from ("env", "file", "default", "override"), for
// get_config_sources. Keys of the configuration that are not listed have no
// known source and are not reported by that tool.
func RegisterConfigSources(name string, sources map[string]string) {
	configRegistryMu.Lock()
	defer configRegistryMu.Unlock()
	copied := make(map[string]string, len(sources))
	for k, v := range sources {
		copied[k] = v
	}
	configSources[name] = copied
}

func registerConfigInspector() {
	RegisterTool("get_config_snapshot", "Get all registered config values in one view. Automatically masks sensitive keys (password, secret, token, api_key, private_key, credential). Returns key-value pairs.", nil, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		configRegistryMu.RLock()
		defer configRegistryMu.RUnlock()

		if len(registeredConfigs) == 0 {
			return map[string]any{
				"message": "No configs registered. Call debugagent.RegisterConfig(name, config) to enable config inspection.",
				"count":   0,
			}, nil
		}

		configs := make([]map[string]any, 0, len(registeredConfigs))
		maskedCount := 0

		for name, cfg := range registeredConfigs {
			entry := map[string]any{"name": name}
			fields, masked := flattenConfig(cfg)
			entry["values"] = fields
			entry["field_count"] = len(fields)
			entry["masked_fields"] = masked
			maskedCount += masked
			configs = append(configs, entry)
		}

		return map[string]any{
			"count":        len(registeredConfigs),
			"configs":      configs,
			"total_masked": maskedCount,
		}, nil
	})

	RegisterTool("get_env_vars", "Get process environment variables with optional prefix filter. Masks sensitive values (password, secret, token, api_key, private_key, credential).", map[string]ToolParam{
		"prefix": {Type: "string", Description: "Optional prefix to filter environment variables (e.g. 'APP_', 'REDIS_')", Required: false},
	}, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		prefix, _ := args["prefix"].(string)

		envVars := os.Environ()
		result := make(map[string]string, len(envVars))
		maskedCount := 0

		for _, env := range envVars {
			if prefix != "" && !strings.HasPrefix(env, prefix) {
				continue
			}
			idx := indexOfByte(env, '=')
			if idx < 0 {
				continue
			}
			key := env[:idx]
			value := env[idx+1:]
			if isSensitiveKeyName(key) {
				result[key] = redactedMask
				maskedCount++
			} else {
				redactedVal := redactString(value)
				result[key] = redactedVal
				if redactedVal != value {
					maskedCount++
				}
			}
		}

		return map[string]any{
			"count":        len(result),
			"masked_count": maskedCount,
			"env_vars":     result,
			"prefix":       prefix,
		}, nil
	})

	RegisterTool("get_config_diff", "Compare registered config values against their defaults (shows overrides). Returns fields where actual differs from expected.", nil, func(args map[string]any) (any, error) {
		defer func() {
			if r := recover(); r != nil {
			}
		}()

		configRegistryMu.RLock()
		defer configRegistryMu.RUnlock()

		if len(registeredConfigs) == 0 {
			return map[string]any{
				"message": "No configs registered. Call debugagent.RegisterConfig(name, config) to enable config inspection.",
				"count":   0,
			}, nil
		}

		diffs := make([]map[string]any, 0)
		overrideCount := 0

		for name, cfg := range registeredConfigs {
			fields, _ := flattenConfig(cfg)

			// Check each field for env override
			for key, value := range fields {
				// Derive env var name: CONFIGNAME_FIELDNAME
				envKey := strings.ToUpper(name + "_" + key)
				envKey = strings.ReplaceAll(envKey, " ", "_")
				envKey = strings.ReplaceAll(envKey, "-", "_")

				envVal := getenv(envKey)
				if envVal != "" {
					isMasked := isSensitiveKeyName(key)
					displayActual := value
					if isMasked {
						displayActual = redactedMask
					} else {
						displayActual = redactString(value)
					}
					diffs = append(diffs, map[string]any{
						"config":       name,
						"field":        key,
						"default":      displayActual,
						"env_override": isMasked,
						"env_key":      envKey,
					})
					overrideCount++
				}
			}
		}

		return map[string]any{
			"count":          len(diffs),
			"override_count": overrideCount,
			"diffs":          diffs,
		}, nil
	})
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// flattenConfig uses reflection to extract all fields from a config struct/map
// into a flat key-value map, masking sensitive keys and nested/value secrets
// with the uniform [REDACTED] marker.
func flattenConfig(cfg any) (map[string]string, int) {
	result := map[string]string{}
	maskedCount := 0

	defer func() {
		if r := recover(); r != nil {
			// On any reflection error, return what we have
		}
	}()

	if cfg == nil {
		return result, 0
	}

	rv := reflect.ValueOf(cfg)
	if rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return result, 0
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Struct:
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			field := rt.Field(i)
			fieldValue := rv.Field(i)

			// Skip unexported fields
			if !fieldValue.CanInterface() {
				continue
			}

			// Use json tag if available, otherwise field name
			name := field.Name
			jsonTag := field.Tag.Get("json")
			if jsonTag != "" {
				if commaIdx := strings.Index(jsonTag, ","); commaIdx >= 0 {
					name = jsonTag[:commaIdx]
				} else {
					name = jsonTag
				}
				if name == "-" {
					continue // skip fields explicitly excluded from JSON
				}
			}

			if isSensitiveKeyName(name) || isSensitiveKeyName(field.Name) {
				result[name] = redactedMask
				maskedCount++
			} else {
				strVal, wasRedacted := stringifyRedactedValue(fieldValue)
				result[name] = strVal
				if wasRedacted {
					maskedCount++
				}
			}
		}

	case reflect.Map:
		for _, key := range rv.MapKeys() {
			name := fmtSprintf("%v", key.Interface())
			if isSensitiveKeyName(name) {
				result[name] = redactedMask
				maskedCount++
			} else {
				strVal, wasRedacted := stringifyRedactedValue(rv.MapIndex(key))
				result[name] = strVal
				if wasRedacted {
					maskedCount++
				}
			}
		}

	default:
		// For non-struct/map types, just stringify with value redaction
		strVal, wasRedacted := stringifyRedactedValue(rv)
		result["value"] = strVal
		if wasRedacted {
			maskedCount++
		}
	}

	return result, maskedCount
}

// stringifyRedactedValue converts a reflect.Value to a redacted string.
// Nested structs, maps, and slices are recursively redacted before serialization.
func stringifyRedactedValue(rv reflect.Value) (string, bool) {
	defer func() {
		if r := recover(); r != nil {
		}
	}()

	if !rv.IsValid() {
		return "", false
	}

	switch rv.Kind() {
	case reflect.Ptr:
		if rv.IsNil() {
			return "<nil>", false
		}
		return stringifyRedactedValue(rv.Elem())
	case reflect.Interface:
		if rv.IsNil() {
			return "<nil>", false
		}
		return stringifyRedactedValue(rv.Elem())
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array:
		if rv.CanInterface() {
			redacted := redactValue(rv.Interface())
			if b, err := json.Marshal(redacted); err == nil {
				out := string(b)
				return out, strings.Contains(out, redactedMask)
			}
			raw := fmtSprintf("%v", redacted)
			out := redactString(raw)
			return out, strings.Contains(out, redactedMask)
		}
	}

	raw := stringifyValue(rv)
	out := redactString(raw)
	return out, out != raw
}

// stringifyValue converts a reflect.Value to a string representation.
func stringifyValue(rv reflect.Value) string {
	defer func() {
		if r := recover(); r != nil {
		}
	}()

	if !rv.IsValid() {
		return ""
	}

	switch rv.Kind() {
	case reflect.String:
		return rv.String()
	case reflect.Bool:
		if rv.Bool() {
			return "true"
		}
		return "false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fmtSprintf("%d", rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fmtSprintf("%d", rv.Uint())
	case reflect.Float32, reflect.Float64:
		return fmtSprintf("%v", rv.Float())
	case reflect.Ptr:
		if rv.IsNil() {
			return "<nil>"
		}
		return stringifyValue(rv.Elem())
	case reflect.Slice, reflect.Array:
		return fmtSprintf("%v", rv.Interface())
	case reflect.Map:
		return fmtSprintf("%v", rv.Interface())
	case reflect.Interface:
		return fmtSprintf("%v", rv.Interface())
	default:
		return fmtSprintf("%v", rv.Interface())
	}
}
