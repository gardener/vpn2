package health

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OpenVPN Server Readiness/Liveness", func() {
	type testCase struct {
		name        string
		isHA        bool
		expectAlive bool
		expectReady bool
	}

	timeLine := regexp.MustCompile(`(?m)^TIME,.*$`)

	// prepareStatusFile copies the fixture to a temp dir. If fresh is true, the `TIME` line is set to now,
	// otherwise the (old) fixture timestamp is kept so that the status is stale.
	// A missing fixture stays missing.
	prepareStatusFile := func(name string, fresh bool) string {
		dst := filepath.Join(GinkgoT().TempDir(), name)
		data, err := os.ReadFile(filepath.Join("test", name))
		if os.IsNotExist(err) {
			return dst
		}
		Expect(err).NotTo(HaveOccurred())
		if fresh {
			now := time.Now().UTC()
			data = timeLine.ReplaceAll(data, []byte(fmt.Sprintf("TIME,%s,%d", now.Format(time.DateTime), now.Unix())))
		}
		Expect(os.WriteFile(dst, data, 0o600)).To(Succeed())
		return dst
	}

	// Define test cases for each fixture and mode
	cases := []testCase{
		// openvpn-ready.status
		{"openvpn-ready.status", false, true, true},
		{"openvpn-ready.status", true, true, true},
		// openvpn-not-ready.status
		{"openvpn-not-ready.status", false, true, false},
		{"openvpn-not-ready.status", true, true, false},
		// openvpn-nonha-ready.status
		{"openvpn-nonha-ready.status", false, true, true},
		{"openvpn-nonha-ready.status", true, true, false},
		// openvpn-empty.status
		{"openvpn-empty.status", false, false, true},
		{"openvpn-empty.status", true, false, false},
		// openvpn-ready-ipv6.status
		{"openvpn-ready-ipv6.status", false, true, true},
		{"openvpn-ready-ipv6.status", true, true, true},
		// openvpn27-ready-ipv6.status
		{"openvpn27-ready-ipv6.status", false, true, true},
		{"openvpn27-ready-ipv6.status", true, true, true},
		// does-not-exist.status
		{"does-not-exist.status", false, false, false},
		{"does-not-exist.status", true, false, false},
	}

	for _, c := range cases {
		tc := c // capture range variable
		It("checks IsAlive and IsReady for "+tc.name+" (HA="+func() string {
			if tc.isHA {
				return "true"
			}
			return "false"

		}()+")", func() {
			cfg := NewDefaultConfig()
			cfg.OpenVPNStatusPath = prepareStatusFile(tc.name, tc.expectAlive)
			cfg.IsHA = tc.isHA

			alive := IsAlive(cfg, logr.Discard())
			Expect(alive).To(Equal(tc.expectAlive), "IsAlive failed for "+tc.name)

			ready := IsReady(cfg, logr.Discard())
			Expect(ready).To(Equal(tc.expectReady), "IsReady failed for "+tc.name)
		})
	}
})
