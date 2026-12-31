// Package proxy implements the reverse proxy use case.
package proxy

import (
	"fmt"
	"net"

	"github.com/bnema/gordon/internal/domain"
)

// isBlockedIP reports whether an external route must not reach ip: anything
// that is not a public unicast address, including the unspecified address
// (which dials the local host) and IPv6 forms embedding a non-public IPv4.
func isBlockedIP(ip net.IP) bool {
	return !domain.IsPublicIP(ip)
}

// IsBlockedTarget checks if a target host is in a blocked network range.
// It handles both IP addresses and hostnames (via DNS resolution).
// Returns (blocked, error) where error indicates DNS resolution failure.
//
// SECURITY: This function is used to prevent SSRF attacks by blocking
// requests to internal networks, localhost, and cloud metadata endpoints.
func IsBlockedTarget(host string) (bool, error) {
	// First, try to parse as IP directly
	if ip := net.ParseIP(host); ip != nil {
		return isBlockedIP(ip), nil
	}

	// Not an IP address, resolve DNS
	ips, err := net.LookupIP(host)
	if err != nil {
		// DNS resolution failed - block by default for safety
		// This prevents DNS rebinding attacks where an attacker controls
		// a domain that initially resolves to a public IP, then later
		// resolves to an internal IP.
		return true, fmt.Errorf("DNS resolution failed for %s: %w", host, err)
	}

	if len(ips) == 0 {
		// No IPs resolved - block for safety
		return true, fmt.Errorf("no IP addresses found for %s", host)
	}

	// Check all resolved IPs - block if ANY resolve to a blocked network
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return true, nil
		}
	}

	return false, nil
}

// ValidateExternalRouteTarget validates that an external route target
// is safe to proxy to. Returns domain.ErrSSRFBlocked if the target
// resolves to an internal/blocked network.
func ValidateExternalRouteTarget(host string) error {
	blocked, err := IsBlockedTarget(host)
	if err != nil {
		// DNS error - treat as blocked for security
		return fmt.Errorf("%w: %v", domain.ErrSSRFBlocked, err)
	}
	if blocked {
		return domain.ErrSSRFBlocked
	}
	return nil
}

// ResolveAndValidateHost resolves DNS for a hostname and returns the first
// resolved IP that is a public address. If all resolved IPs are
// blocked, returns ErrSSRFBlocked. For raw IP addresses, validates and returns
// them directly.
//
// SECURITY: This function pins DNS resolution to prevent TOCTOU/DNS-rebinding
// attacks where a hostname resolves to a public IP during validation but to a
// private IP when the proxy actually connects.
func ResolveAndValidateHost(host string) (string, error) {
	// If already an IP address, validate and return directly
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return "", domain.ErrSSRFBlocked
		}
		return host, nil
	}

	// Resolve DNS
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("%w: DNS resolution failed for %s: %v", domain.ErrSSRFBlocked, host, err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("%w: no IP addresses found for %s", domain.ErrSSRFBlocked, host)
	}

	// Find the first non-blocked IP
	for _, ip := range ips {
		if !isBlockedIP(ip) {
			return ip.String(), nil
		}
	}

	return "", domain.ErrSSRFBlocked
}
