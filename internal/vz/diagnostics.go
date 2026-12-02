package vz

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// PreparationNetwork observes the recorded DHCP address and host ARP table.
// It does not probe, modify network configuration, or start a stopped guest.
func (s *Store) PreparationNetwork(ctx context.Context, name string) (string, string, error) {
	dir, err := s.path(name)
	if err != nil {
		return "", "", err
	}
	c, err := readConfig(dir)
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile("/var/db/dhcpd_leases")
	if err != nil {
		return "", "", err
	}
	ips := leaseIPs(string(data), c.MAC)
	if len(ips) == 0 {
		return "", "", errors.New("no DHCP lease found for VM MAC")
	}
	ip := ips[len(ips)-1]
	call, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(call, "/usr/sbin/arp", "-n", ip).CombinedOutput()
	if len(output) > 2048 {
		output = output[:2048]
	}
	return ip, string(output), err
}
