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
)

var _ = Describe("GetTunnelControllerConfig", func() {
	var (
		logger logr.Logger
	)

	BeforeEach(func() {
		logger = funcr.New(func(prefix, args string) {
			GinkgoT().Logf("%s: %s", prefix, args)
		}, funcr.Options{})
	})

	It("returns the default configuration if no environment variables are set", func() {
		cfg, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).To(Equal(config.DefaultTunnelControllerConfig()))
	})

	It("applies the environment variable overrides", func() {
		GinkgoT().Setenv("HA_VPN_CLIENTS", "10")
		GinkgoT().Setenv("WATCHDOG_WINDOW_SIZE", "20")
		GinkgoT().Setenv("WATCHDOG_THRESHOLD", "6")
		GinkgoT().Setenv("WATCHDOG_COOLDOWN", "30")

		cfg, err := config.GetTunnelControllerConfig(logger)

		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.HAVPNClients).To(Equal(10))
		Expect(cfg.WatchdogWindowSize).To(Equal(20))
		Expect(cfg.WatchdogThreshold).To(Equal(6))
		Expect(cfg.WatchdogCooldown).To(Equal(30))
	})

	It("does not carry parsed values over to later calls", func() {
		GinkgoT().Setenv("HA_VPN_CLIENTS", "5")
		cfg1, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg1.HAVPNClients).To(Equal(5))

		GinkgoT().Setenv("HA_VPN_CLIENTS", "")
		cfg2, err := config.GetTunnelControllerConfig(logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg2).To(Equal(config.DefaultTunnelControllerConfig()))
		Expect(cfg1.HAVPNClients).To(Equal(5))
	})
})
