package debugagent

import (
	"context"
	"net"
	"os"
	"runtime"
)

func registerNetworkInspector() {
	RegisterTool("get_network_stats", "Get network-related info: local addresses, hostname, active goroutines, connection overview", nil, func(args map[string]any) (any, error) {
		return map[string]any{
			"goroutines":      runtime.NumGoroutine(),
			"hostname":        getHostname(),
			"local_addresses": getLocalAddresses(),
			"interfaces":      getInterfaceInfo(),
		}, nil
	})

	RegisterToolWithContext("get_dns_info", "DNS resolver configuration (nameservers, search domains, ndots) and a timed lookup of a hostname; performs a DNS lookup only, no connection", map[string]ToolParam{
		"hostname": {Type: "string", Description: "Hostname to resolve (default: localhost)", Required: false},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		hostname := "localhost"
		if h, ok := args["hostname"].(string); ok && h != "" {
			hostname = h
		}
		return dnsInfoWithContext(ctx, hostname), nil
	})
}

func getHostname() string {
	h, _ := os.Hostname()
	return h
}

func getLocalAddresses() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return []string{}
	}
	result := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		result = append(result, addr.String())
	}
	return result
}

func getInterfaceInfo() []map[string]any {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	result := make([]map[string]any, 0, len(ifaces))
	for _, iface := range ifaces {
		entry := map[string]any{
			"name":  iface.Name,
			"index": iface.Index,
			"mtu":   iface.MTU,
			"flags": iface.Flags.String(),
		}
		addrs, err := iface.Addrs()
		if err == nil {
			addrStrs := make([]string, 0, len(addrs))
			for _, a := range addrs {
				addrStrs = append(addrStrs, a.String())
			}
			entry["addresses"] = addrStrs
		}
		result = append(result, entry)
	}
	return result
}
