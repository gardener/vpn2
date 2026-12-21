// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gardener/vpn2/pkg/config"
	"github.com/gardener/vpn2/pkg/network"
)

var _ = Describe("GetTunnelControllerConfig", func() {
	var (
		logger        logr.Logger
		defaultConfig *config.TunnelController
	)

	BeforeEach(func() {
		logger = funcr.New(func(prefix, args string) {
			GinkgoT().Logf("%s: %s", prefix, args)
		}, funcr.Options{})
		defaultConfig = config.DefaultTunnelControllerConfig()
	})

	It("returns the default configuration if no environment variables override it", func() {
		cfg, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).To(Equal(defaultConfig))
	})

	It("applies the environment variable overrides", func() {
		GinkgoT().Setenv("HA_VPN_CLIENTS", "10")
		GinkgoT().Setenv("WATCHDOG_WINDOW_SIZE", "20")
		GinkgoT().Setenv("WATCHDOG_THRESHOLD", "6")
		GinkgoT().Setenv("WATCHDOG_COOLDOWN", "30")
		GinkgoT().Setenv("VPN_NETWORK", "fd8f:cafe:face:1::/64")

		cfg, err := config.GetTunnelControllerConfig(logger)

		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.HAVPNClients).To(Equal(10))
		Expect(cfg.WatchdogWindowSize).To(Equal(20))
		Expect(cfg.WatchdogThreshold).To(Equal(6))
		Expect(cfg.WatchdogCooldown).To(Equal(30))
		Expect(cfg.VPNNetwork).To(Equal(network.ParseIPNetIgnoreError("fd8f:cafe:face:1::/64")))
	})

	It("does not carry parsed values over to later calls", func() {
		GinkgoT().Setenv("HA_VPN_CLIENTS", "5")
		cfg1, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg1.HAVPNClients).To(Equal(5))

		GinkgoT().Setenv("HA_VPN_CLIENTS", "")
		cfg2, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg2).To(Equal(defaultConfig))
		Expect(cfg1.HAVPNClients).To(Equal(5))
	})

	It("keeps the default VPN network if VPN_NETWORK is empty", func() {
		GinkgoT().Setenv("VPN_NETWORK", "")
		cfg, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.VPNNetwork).To(Equal(config.DefaultVPNNetwork()))
	})

	It("fails with wrong VPN_NETWORK CIDR size", func() {
		GinkgoT().Setenv("VPN_NETWORK", "fd8f:6d53:b97a:1::/120")
		_, err := config.GetTunnelControllerConfig(logger)
		Expect(err).To(HaveOccurred())
	})

	It("fails with non-CIDR VPN_NETWORK", func() {
		GinkgoT().Setenv("VPN_NETWORK", "banana")
		_, err := config.GetTunnelControllerConfig(logger)
		Expect(err).To(HaveOccurred())
	})

})
