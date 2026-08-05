package main

import (
	"fmt"
	"net"
	"net/netip"
)

// Tailscale hands out addresses from the CGNAT range, so a machine's tailnet
// IPv4 is identifiable without shelling out to the tailscale CLI.
var tailnetPrefix = netip.MustParsePrefix("100.64.0.0/10")

// resolveAddr expands the special host "tailscale" to this machine's tailnet
// IPv4, leaving anything else untouched.
//
// Resolved at startup rather than written into config, for the same reason
// breakwater does it: a node's tailnet IP is not a constant, and a hardcoded one
// silently points at nothing after it changes. Binding by name is not possible
// for a listener, so startup resolution is the closest equivalent — an address
// change is repaired by restarting the agent rather than editing a file.
func resolveAddr(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%q is not host:port: %w", addr, err)
	}

	if host != "tailscale" {
		return addr, nil
	}

	ip, err := tailnetIPv4()
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func tailnetIPv4() (netip.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, fmt.Errorf("listing interfaces: %w", err)
	}

	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			ip := prefix.Addr()
			if ip.Is4() && tailnetPrefix.Contains(ip) {
				return ip, nil
			}
		}
	}

	return netip.Addr{}, fmt.Errorf("no tailnet IPv4 (100.64.0.0/10) found — is Tailscale up?")
}
