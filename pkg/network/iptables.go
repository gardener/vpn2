// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/coreos/go-iptables/iptables"
	"github.com/go-logr/logr"

	"github.com/gardener/vpn2/pkg/constants"
)

// NewIPTables wraps the creation of IPTables to patch the path to the correct implementation binary.
// It has been introduced to avoid the risk that the command doesn't work due to missing kernel modules.
func NewIPTables(log logr.Logger, proto iptables.Protocol) (*iptables.IPTables, error) {
	for _, suffix := range []string{"legacy", "nft"} {
		if path := "/usr/sbin/iptables-" + suffix; iptablesWorks(path) {
			log.Info("using iptables backend " + suffix)
			return iptables.New(iptables.IPFamily(proto), iptables.Path(adjustPath(path, proto)))
		}
	}

	return nil, fmt.Errorf("could not find iptables backend")
}

func adjustPath(path string, proto iptables.Protocol) string {
	if proto == iptables.ProtocolIPv6 {
		return strings.ReplaceAll(path, "iptables-", "ip6tables-")
	}
	return path
}

// ReplaceMarkRule atomically replaces the MARK rule at position clientIndex+1 (1-based) in the
// SHOOT_MARK mangle chain. The rulespec is reconstructed identically to SetMarkRules — same
// statistic probability based on numClients and position — but with newMark as the target mark.
// Using iptables -R is a single kernel call with no add/delete gap.
func ReplaceMarkRule(log logr.Logger, clientIndex, numClients, newMark int) error {
	args := BuildMarkRuleArgs(clientIndex, numClients, newMark)
	for _, protocol := range []iptables.Protocol{iptables.ProtocolIPv4, iptables.ProtocolIPv6} {
		ipt, err := NewIPTables(log, protocol)
		if err != nil {
			return err
		}
		if err := ipt.Replace("mangle", constants.ShootMarkChain, clientIndex+1, args...); err != nil {
			return fmt.Errorf("error replacing MARK rule for client %d: %w", clientIndex, err)
		}
	}
	return nil
}

// BuildMarkRuleArgs constructs the iptables rulespec for a MARK rule at position clientIndex
// (0-based) in a chain of numClients rules, setting the mark to newMark. The statistic
// probability mirrors SetMarkRules: 1/(numClients-clientIndex) so the overall distribution
// across all healthy rules is uniform.
func BuildMarkRuleArgs(clientIndex, numClients, newMark int) []string {
	remaining := numClients - clientIndex
	args := []string{"-m", "conntrack", "--ctstate", "NEW", "-m", "mark", "--mark", "0"}
	if remaining > 1 {
		args = append(args, "-m", "statistic", "--mode", "random", "--probability", fmt.Sprintf("%f", 1.0/float64(remaining)))
	}
	return append(args, "-j", "MARK", "--set-mark", strconv.Itoa(newMark))
}

func iptablesWorks(path string) bool {
	// check both iptables and ip6tables
	return exec.Command(path, "-L").Run() == nil && exec.Command(adjustPath(path, iptables.ProtocolIPv6), "-L").Run() == nil // #nosec: G204 -- Command line is completely static "/usr/sbin/(iptables|ip6tables)-(legacy|nft) -L".
}
