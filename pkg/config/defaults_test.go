// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gardener/vpn2/pkg/config"
	"github.com/gardener/vpn2/pkg/constants"
)

var _ = Describe("DefaultVPNNetwork", func() {
	It("returns the default VPN network", func() {
		actualCIDR := config.DefaultVPNNetwork()
		Expect(actualCIDR.String()).To(Equal(constants.DefaultVPNNetwork))
	})
	It("pins the default VPN network to its literal value", func() {
		// Literal on purpose: changing the default must also change this test.
		Expect(config.DefaultVPNNetwork().String()).To(Equal("fd8f:6d53:b97a:1::/64"))
	})
	It("returns independent instances", func() {
		cidr1 := config.DefaultVPNNetwork()
		cidr2 := config.DefaultVPNNetwork()

		// two calls give equal values..
		Expect(cidr1.Equal(cidr2)).To(BeTrue())
		Expect(cidr1.IP).NotTo(BeEmpty())
		Expect(cidr1.Mask).NotTo(BeEmpty())

		// ...but mutating one in place
		for i := range cidr1.IP {
			cidr1.IP[i] = 0xff
		}
		for i := range cidr1.Mask {
			cidr1.Mask[i] = 0x00
		}

		// ...changes only that one
		Expect(cidr1.Equal(cidr2)).To(BeFalse())
		Expect(cidr2.String()).To(Equal(constants.DefaultVPNNetwork))
	})
})
