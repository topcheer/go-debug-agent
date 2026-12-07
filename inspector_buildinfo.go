package debugagent

import (
	"runtime/debug"
)

func registerBuildInfoInspector() {
	RegisterTool("get_module_deps", "List all module dependencies with versions and checksums", nil, func(args map[string]any) (any, error) {
		info, ok := debug.ReadBuildInfo()
		if !ok {
			return map[string]any{"error": "Build info not available"}, nil
		}

		deps := make([]map[string]any, 0, len(info.Deps))
		for _, d := range info.Deps {
			entry := map[string]any{
				"path":     d.Path,
				"version":  d.Version,
				"sum":      d.Sum,
				"replaced": d.Replace != nil,
			}
			if d.Replace != nil {
				entry["replace_path"] = d.Replace.Path
				entry["replace_version"] = d.Replace.Version
			}
			deps = append(deps, entry)
		}

		return map[string]any{
			"main_module":      info.Main.Path,
			"main_version":     info.Main.Version,
			"dependency_count": len(deps),
			"dependencies":     deps,
		}, nil
	})
}
