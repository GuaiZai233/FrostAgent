package instanceconfig

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Default listener addresses can be overridden at link time for container builds.
// SQL settings take precedence, subject to container listener isolation.
var (
	DefaultListenAddr   = "127.0.0.1:11024"
	DefaultWSListenAddr = "127.0.0.1:11023"
	// ContainerManagement enables the Docker host publication auth policy.
	ContainerManagement = "false"
	// Host-network builds retain the connector's loopback-only listener policy.
	ManagementLoopbackOnly = "false"
)

// ValidateListeners checks the final management and adapter listener syntax
// and, in container builds, the listener isolation policy. It performs no I/O,
// so settings validation and listener application share one result.
func ValidateListeners(listenAddr, wsListenAddr string) error {
	for _, listener := range []struct{ name, address string }{{"management", listenAddr}, {"adapter", wsListenAddr}} {
		host, port, err := net.SplitHostPort(listener.address)
		if err != nil {
			return fmt.Errorf("invalid %s listener %q: %w", listener.name, listener.address, err)
		}
		if !validListenerHost(host) {
			return fmt.Errorf("invalid %s listener %q: host must be empty, an IP address, or a hostname", listener.name, listener.address)
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			return fmt.Errorf("invalid %s port: %w", listener.name, err)
		}
	}
	if ContainerManagement == "true" || ManagementLoopbackOnly == "true" {
		return ValidateContainerListeners(listenAddr, wsListenAddr)
	}
	return nil
}

// validListenerHost accepts the host forms net.Listen can bind without
// resolving anything here: empty (all interfaces), an IP address with an
// optional zone, or an RFC 1123 hostname.
func validListenerHost(host string) bool {
	if host == "" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	// A dotted all-numeric name is a malformed IPv4 address, not a hostname.
	if len(host) > 253 || strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
				return false
			}
		}
	}
	return true
}

// ValidateContainerListeners keeps management separate from adapter ingress.
// Bridge builds allow wildcard or loopback listeners; host builds require loopback.
func ValidateContainerListeners(listenAddr, wsListenAddr string) error {
	if ManagementLoopbackOnly == "true" {
		return ValidateListenerIsolation(listenAddr, wsListenAddr)
	}
	return validateListenerPorts(listenAddr, wsListenAddr)
}

// ValidateListenerIsolation prevents SQL settings from exposing management routes
// outside the connector's shared network namespace, including through a shared port.
func ValidateListenerIsolation(listenAddr, wsListenAddr string) error {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid management listener: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("container management listener must use a loopback IP address")
	}
	return validateListenerPorts(listenAddr, wsListenAddr)
}

func validateListenerPorts(listenAddr, wsListenAddr string) error {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid management listener: %w", err)
	}
	managementPort, err := net.LookupPort("tcp", port)
	if err != nil {
		return fmt.Errorf("invalid management port: %w", err)
	}
	_, wsPort, err := net.SplitHostPort(wsListenAddr)
	if err != nil {
		return fmt.Errorf("invalid adapter listener: %w", err)
	}
	adapterPort, err := net.LookupPort("tcp", wsPort)
	if err != nil {
		return fmt.Errorf("invalid adapter port: %w", err)
	}
	if managementPort == adapterPort {
		return fmt.Errorf("container management and adapter listeners must use different ports")
	}
	return nil
}
