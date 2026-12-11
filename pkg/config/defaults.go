// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"github.com/gardener/vpn2/pkg/constants"
	"github.com/gardener/vpn2/pkg/network"
)

// DefaultVPNNetwork returns an independent copy of the VPN IPv6 network
func DefaultVPNNetwork() network.CIDR {
	cidr, err := network.ParseIPNet(constants.DefaultVPNNetwork)
	if err != nil {
		panic(err) // constant is hardcoded -> programming error
	}
	return cidr
}
