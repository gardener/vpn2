package tunnel

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gardener/gardener/pkg/logger"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sys/unix"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/gardener/vpn2/pkg/config"
	"github.com/gardener/vpn2/pkg/constants"
	"github.com/gardener/vpn2/pkg/network"
	"github.com/gardener/vpn2/pkg/vpn_client"
)

// lockedBuffer wraps bytes.Buffer with a mutex so it is safe for concurrent writes (logger) and reads (test).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ = Describe("Tunnel controller helpers", func() {
	Describe("NewController", func() {
		It("initializes the controller map and nextClean", func() {
			c := NewController(ptr.To(config.DefaultTunnelControllerConfig()))
			Expect(c).NotTo(BeNil())
			Expect(c.kubeApiservers).NotTo(BeNil())
			Expect(c.nextClean.After(time.Now())).To(BeTrue())
			// nextClean should be roughly now + cleanUpPeriod
			Expect(c.nextClean.Before(time.Now().Add(cleanUpPeriod + time.Second))).To(BeTrue())
		})
	})

	Describe("kubeApiserverData.linkName", func() {
		It("builds a name using the last four bytes of the remote address", func() {
			d := &kubeApiserverData{
				remoteAddr: net.ParseIP("2001:db8::cafe:face"),
			}
			Expect(d.linkName()).To(Equal(fmt.Sprintf("%s-cafeface", constants.BondDevice)))
		})

		It("keeps leading zeros of each byte", func() {
			d := &kubeApiserverData{
				remoteAddr: net.ParseIP("2001:db8::a:1"),
			}
			Expect(d.linkName()).To(Equal(fmt.Sprintf("%s-000a0001", constants.BondDevice)))
		})

		It("produces a valid interface name matching the bond0+ iptables wildcard", func() {
			d := &kubeApiserverData{
				remoteAddr: net.ParseIP("2001:db8::ffff:ffff"),
			}
			name := d.linkName()
			Expect(len(name)).To(BeNumerically("<=", unix.IFNAMSIZ-1)) // Linux limit: 15 chars
			Expect(name).To(HavePrefix(constants.BondDevice))          // see vpn_client.SetIPTableRules
		})
	})

	Describe("kubeApiserverData.needsUpdate", func() {
		var d *kubeApiserverData

		BeforeEach(func() {
			d = &kubeApiserverData{
				podIP: net.ParseIP("10.0.0.1"),
			}
		})

		It("returns true when pod IP changes", func() {
			Expect(d.needsUpdate(net.ParseIP("10.0.0.2"))).To(BeTrue())
		})

		It("logs a pod IP change as a bond address conflict", func() {
			logBuf := &lockedBuffer{}
			log, err := logger.NewZapLogger("debug", "text", zap.WriteTo(logBuf))
			Expect(err).NotTo(HaveOccurred())
			d.log = log

			d.needsUpdate(net.ParseIP("10.0.0.2"))
			Expect(logBuf.String()).To(ContainSubstring("bond address conflict"))
		})

		It("returns false when creation is complete", func() {
			d.creationComplete = true
			Expect(d.needsUpdate(net.ParseIP("10.0.0.1"))).To(BeFalse())
		})

		It("respects creationFailureBackoff and returns false when lastCreationFailed is recent", func() {
			t := time.Now()
			d.lastCreationFailed = &t
			d.creationComplete = false
			Expect(d.needsUpdate(net.ParseIP("10.0.0.1"))).To(BeFalse())
		})

		It("returns true when lastCreationFailed is older than backoff", func() {
			old := time.Now().Add(-creationFailureBackoff - time.Second)
			d.lastCreationFailed = &old
			d.creationComplete = false
			Expect(d.needsUpdate(net.ParseIP("10.0.0.1"))).To(BeTrue())
		})
	})

	Describe("kubeApiserverData.isOutdated", func() {
		It("returns true when lastSeen is older than expirationDuration", func() {
			d := &kubeApiserverData{}
			d.lastSeen = time.Now().Add(-expirationDuration - time.Second)
			Expect(d.isOutdated()).To(BeTrue())
		})

		It("returns false when lastSeen is recent", func() {
			d := &kubeApiserverData{}
			d.lastSeen = time.Now()
			Expect(d.isOutdated()).To(BeFalse())
		})
	})

	Describe("Controller.register", func() {
		var (
			c         *Controller
			localAddr net.IP
			podIP     net.IP
		)

		// remote returns a distinct remote bond address per index.
		remote := func(i int) net.IP {
			return net.ParseIP(fmt.Sprintf("2001:db8::1:%x", i))
		}

		BeforeEach(func() {
			c = NewController(ptr.To(config.DefaultTunnelControllerConfig()))
			c.maxKubeApiservers = 2
			localAddr = net.ParseIP("2001:db8::b:0")
			podIP = net.ParseIP("10.0.0.5").To4()
		})

		It("defaults the limit to 64", func() {
			c := NewController(ptr.To(config.DefaultTunnelControllerConfig()))
			Expect(c.maxKubeApiservers).To(Equal(64))
		})

		It("registers new kube-apiservers below the limit", func() {
			for i := range 2 {
				data, err := c.register(logr.Discard(), localAddr, remote(i), podIP)
				Expect(err).NotTo(HaveOccurred())
				Expect(data).NotTo(BeNil())
				Expect(data.remoteAddr).To(Equal(remote(i)))
				Expect(data.localAddr).To(Equal(localAddr))
				Expect(data.podIP).To(Equal(podIP))
				Expect(data.isOutdated()).To(BeFalse())
			}
			Expect(c.kubeApiservers).To(HaveLen(2))
		})

		It("rejects a new kube-apiserver at the limit", func() {
			for i := range 2 {
				_, err := c.register(logr.Discard(), localAddr, remote(i), podIP)
				Expect(err).NotTo(HaveOccurred())
			}

			data, err := c.register(logr.Discard(), localAddr, remote(2), podIP)
			Expect(err).To(MatchError(ContainSubstring("limit")))
			Expect(data).To(BeNil())
			Expect(c.kubeApiservers).To(HaveLen(2))
			Expect(c.kubeApiservers).NotTo(HaveKey(remote(2).String()))
		})

		It("keeps returning already registered kube-apiservers at the limit", func() {
			first, err := c.register(logr.Discard(), localAddr, remote(0), podIP)
			Expect(err).NotTo(HaveOccurred())
			_, err = c.register(logr.Discard(), localAddr, remote(1), podIP)
			Expect(err).NotTo(HaveOccurred())

			again, err := c.register(logr.Discard(), localAddr, remote(0), podIP)
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(BeIdenticalTo(first))
			Expect(c.kubeApiservers).To(HaveLen(2))
		})

		It("accepts a new kube-apiserver again once an outdated one is cleaned up", func() {
			old, err := c.register(logr.Discard(), localAddr, remote(0), podIP)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.kubeApiservers).To(HaveLen(1))

			_, err = c.register(logr.Discard(), localAddr, remote(1), podIP)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.kubeApiservers).To(HaveLen(2))

			old.lastSeen = time.Now().Add(-expirationDuration - time.Second)
			c.clean() // no link exists for the entry, so deleting it is a no-op
			Expect(c.kubeApiservers).To(HaveLen(1))

			_, err = c.register(logr.Discard(), localAddr, remote(2), podIP)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.kubeApiservers).To(HaveLen(2))
			Expect(c.kubeApiservers).NotTo(HaveKey(remote(0).String()))
		})
	})

	Describe("logThrottle.allow", func() {
		var (
			th    *logThrottle
			start time.Time
		)

		BeforeEach(func() {
			th = &logThrottle{interval: 10 * time.Second}
			start = time.Now()
		})

		It("allows the first call with 0 suppressed", func() {
			suppressed, ok := th.allow(start)
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(0))
		})

		It("suppresses calls within the interval", func() {
			_, ok := th.allow(start)
			Expect(ok).To(BeTrue())

			for _, offset := range []time.Duration{0, time.Second, 5 * time.Second, th.interval - time.Nanosecond} {
				_, ok := th.allow(start.Add(offset))
				Expect(ok).To(BeFalse(), "offset %s", offset)
			}
		})

		It("allows again once the interval has elapsed", func() {
			_, ok := th.allow(start)
			Expect(ok).To(BeTrue())

			suppressed, ok := th.allow(start.Add(th.interval))
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(0))
		})

		It("reports the number of suppressed calls on the next allowed call and resets the counter", func() {
			_, ok := th.allow(start)
			Expect(ok).To(BeTrue())

			for i := 1; i <= 3; i++ {
				_, ok := th.allow(start.Add(time.Duration(i) * time.Second))
				Expect(ok).To(BeFalse())
			}

			suppressed, ok := th.allow(start.Add(th.interval))
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(3))

			// counter was reset: the next allowed call reports 0
			suppressed, ok = th.allow(start.Add(2 * th.interval))
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(0))
		})

		It("returns the running number of suppressed calls when a call is suppressed", func() {
			_, ok := th.allow(start)
			Expect(ok).To(BeTrue())

			for i := 1; i <= 3; i++ {
				suppressed, ok := th.allow(start.Add(time.Duration(i) * time.Second))
				Expect(ok).To(BeFalse())
				Expect(suppressed).To(Equal(i), "call %d", i)
			}

			// the count restarts after an allowed call
			suppressed, ok := th.allow(start.Add(th.interval))
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(3))

			suppressed, ok = th.allow(start.Add(th.interval + time.Second))
			Expect(ok).To(BeFalse())
			Expect(suppressed).To(Equal(1))
		})

		It("measures the interval from the last allowed call, not the last suppressed call", func() {
			_, ok := th.allow(start)
			Expect(ok).To(BeTrue())

			_, ok = th.allow(start.Add(9 * time.Second))
			Expect(ok).To(BeFalse())

			// 10s after the last allowed call, although only 1s after the last suppressed one
			suppressed, ok := th.allow(start.Add(10 * time.Second))
			Expect(ok).To(BeTrue())
			Expect(suppressed).To(Equal(1))
		})

		It("with a zero interval allows every call", func() {
			th = &logThrottle{}
			for i := 0; i < 3; i++ {
				suppressed, ok := th.allow(start)
				Expect(ok).To(BeTrue())
				Expect(suppressed).To(Equal(0))
			}
		})
	})

	Describe("admitPacket", func() {
		var (
			// Deliberately not the default VPN network, so the implementation cannot pass by hardcoding it.
			vpnNetwork      = network.ParseIPNetIgnoreError("fd42:1234:5678:9::/64").ToIPNet()
			otherVPNNetwork = network.ParseIPNetIgnoreError("fd42:1234:5678:a::/64").ToIPNet()
			seedSubnet      = network.BondingSeedClientSubnet(vpnNetwork)

			// a valid source: an address from the seed client range
			seedSource  = network.BondingSeedClientAddress(vpnNetwork, "kube-apiserver-0").IP
			validPodIP4 = "10.1.131.61"
			validPodIP6 = "fd00:10:1::3d"
		)

		DescribeTable("admits valid packets and returns the pod IP from the payload",
			func(source net.IP, payload, wantPodIP string) {
				podIP, err := admitPacket(source, []byte(payload), seedSubnet)
				Expect(err).NotTo(HaveOccurred())
				Expect(podIP.Equal(net.ParseIP(wantPodIP))).To(BeTrue(), "got pod IP %s, want %s", podIP, wantPodIP)
			},
			Entry("IPv4 pod IP", seedSource, validPodIP4, validPodIP4),
			Entry("IPv6 pod IP", seedSource, validPodIP6, validPodIP6),
			Entry("another seed client", network.BondingSeedClientAddress(vpnNetwork, "kube-apiserver-1").IP, validPodIP4, validPodIP4),
		)

		DescribeTable("rejects packets with a source outside the seed client range",
			func(source net.IP) {
				podIP, err := admitPacket(source, []byte(validPodIP4), seedSubnet)
				Expect(err).To(HaveOccurred())
				Expect(podIP).To(BeNil())
			},
			Entry("nil source", nil),
			Entry("empty source", net.IP{}),
			Entry("source with invalid length", net.IP{1, 2, 3}),
			Entry("IPv4 source", net.ParseIP("10.0.0.1")),
			Entry("loopback", net.IPv6loopback),
			Entry("unrelated IPv6 address", net.ParseIP("2001:db8::1")),
			Entry("shoot client address of the VPN network", network.BondingShootClientAddress(vpnNetwork, 0).IP),
			Entry("VPN tunnel address of the VPN network", network.HAVPNTunnelNetwork(vpnNetwork.IP, 0).IP),
			Entry("seed client of another VPN network", network.BondingSeedClientAddress(otherVPNNetwork, "kube-apiserver-0").IP),
		)

		DescribeTable("rejects packets with an invalid payload",
			func(payload []byte) {
				podIP, err := admitPacket(seedSource, payload, seedSubnet)
				Expect(err).To(HaveOccurred())
				Expect(podIP).To(BeNil())
			},
			Entry("nil payload", nil),
			Entry("empty payload", []byte{}),
			Entry("not an IP", []byte("not-an-ip")),
			Entry("truncated IPv4", []byte("10.1.131")),
			Entry("truncated IPv4 in the last octet", []byte("10.1.131.")),
			Entry("octet out of range", []byte("10.1.131.256")),
			Entry("leading zeros in an octet", []byte("010.001.131.061")),
			Entry("trailing newline", []byte(validPodIP4+"\n")),
			Entry("leading space", []byte(" "+validPodIP4)),
			Entry("trailing space", []byte(validPodIP4+" ")),
			Entry("trailing NUL byte", []byte(validPodIP4+"\x00")),
			Entry("IP with port", []byte(validPodIP4+":443")),
			Entry("CIDR instead of host IP", []byte("10.1.131.0/24")),
			Entry("IPv6 with zone", []byte("fe80::1%eth0")),
			Entry("bracketed IPv6", []byte("["+validPodIP6+"]")),
			Entry("multiple IPs", []byte(validPodIP4+",10.1.131.62")),
			Entry("valid IP followed by garbage", []byte(validPodIP4+strings.Repeat(" ", 1013))),
			Entry("payload filling the whole read buffer", []byte(strings.Repeat("1", 1024))),
			Entry("payload of the maximum UDP size", []byte(strings.Repeat("1", 65507))),
			Entry("valid IP followed by a maximum-size payload", []byte(validPodIP4+strings.Repeat("1", 65507))),
			Entry("very long run of digits and dots", []byte(strings.Repeat("1.", 32*1024))),
		)

		DescribeTable("rejects pod IPs that are well-formed but not usable as a unicast address",
			func(payload string) {
				podIP, err := admitPacket(seedSource, []byte(payload), seedSubnet)
				Expect(err).To(HaveOccurred())
				Expect(podIP).To(BeNil())
			},
			Entry("IPv4 unspecified", "0.0.0.0"),
			Entry("IPv4 loopback", "127.0.0.1"),
			Entry("IPv4 link-local", "169.254.1.1"),
			Entry("IPv4 multicast", "224.0.0.1"),
			Entry("IPv4 limited broadcast", "255.255.255.255"),
			Entry("IPv6 unspecified", "::"),
			Entry("IPv6 loopback", "::1"),
			Entry("IPv6 link-local", "fe80::1"),
			Entry("IPv6 link-local multicast", "ff02::1"),
			Entry("IPv6 global multicast", "ff0e::1"),
		)

		DescribeTable("returns IPv4 pod IPs in the 4-byte form and IPv6 pod IPs in the 16-byte form",
			func(payload string, wantLen int) {
				podIP, err := admitPacket(seedSource, []byte(payload), seedSubnet)
				Expect(err).NotTo(HaveOccurred())
				Expect(podIP).To(HaveLen(wantLen))
			},
			Entry("IPv4", validPodIP4, net.IPv4len),
			Entry("IPv4-mapped IPv6 is the same address as the IPv4", "::ffff:"+validPodIP4, net.IPv4len),
			Entry("IPv6", validPodIP6, net.IPv6len),
		)

		It("does not modify the given source IP, payload or subnet", func() {
			source := slices.Clone(seedSource)
			payload := []byte(validPodIP4)
			subnet := &net.IPNet{IP: slices.Clone(seedSubnet.IP), Mask: slices.Clone(seedSubnet.Mask)}

			_, err := admitPacket(source, payload, subnet)
			Expect(err).NotTo(HaveOccurred())

			Expect(source).To(Equal(seedSource))
			Expect(payload).To(Equal([]byte(validPodIP4)))
			Expect(subnet).To(Equal(seedSubnet))
		})
	})
})

// Serialized tests because they modify system network state
var _ = Describe("Controller Run", Serial, func() {
	var (
		logBuf *lockedBuffer
		log    logr.Logger
		cfg    *config.VPNClient
		c      *Controller

		// shootAddr is the address the controller listens on, seedAddr simulates a seed client
		shootAddr *net.IPNet
		seedAddr  *net.IPNet
	)

	// send sends payload as a single UDP6 packet from the source address to the controller.
	// source must be configured on the host.
	send := func(source net.IP, payload string) {
		GinkgoHelper()
		conn, err := net.DialUDP("udp6", &net.UDPAddr{IP: source}, &net.UDPAddr{IP: shootAddr.IP, Port: tunnelControllerPort})
		Expect(err).NotTo(HaveOccurred())
		defer conn.Close()

		_, err = conn.Write([]byte(payload))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		logBuf = &lockedBuffer{}
		var err error
		log, err = logger.NewZapLogger("debug", "text", zap.StacktraceLevel(zapcore.PanicLevel), zap.WriteTo(logBuf))
		Expect(err).NotTo(HaveOccurred())
		ctx := context.Background()
		cfg = &config.VPNClient{
			IsShootClient:  true,
			HAVPNServers:   uint(2),
			VPNNetwork:     config.DefaultVPNNetwork(),
			VPNClientIndex: 0,
			BondingMode:    constants.BondingModeActiveBackup,
		}
		_ = exec.Command("mkdir", "-p", "/dev/net").Run()
		_ = exec.Command("mknod", "/dev/net/tun", "c", "10", "200").Run()

		DeferCleanup(func() {
			// clean up created tap + bonding devices
			err := network.DeleteLinkByName(constants.BondDevice)
			Expect(err).NotTo(HaveOccurred())
			for i := 0; i < 2; i++ {
				linkName := fmt.Sprintf("tap%d", i)
				err := network.DeleteLinkByName(linkName)
				Expect(err).NotTo(HaveOccurred())
			}
		})

		err = vpn_client.ConfigureBonding(ctx, log, cfg)
		Expect(err).NotTo(HaveOccurred())

		shootAddr = network.BondingShootClientAddress(cfg.VPNNetwork.ToIPNet(), cfg.VPNClientIndex)

		// Add a seed client address to the loopback device, so we can send packets from the seed range
		// to the controller. The source address only has to be local. It must not be added to the bond
		// device, as the controller listens on the first address of that device.
		// Use a /128 so no route for the whole seed range is added.
		seedAddr = network.BondingSeedClientAddress(cfg.VPNNetwork.ToIPNet(), "kube-apiserver-0")
		loopback, err := netlink.LinkByName("lo")
		Expect(err).NotTo(HaveOccurred())
		seedLoopbackAddr := &netlink.Addr{IPNet: &net.IPNet{IP: seedAddr.IP, Mask: net.CIDRMask(128, 128)}, Flags: unix.IFA_F_NODAD}
		Expect(netlink.AddrAdd(loopback, seedLoopbackAddr)).To(Succeed())
		DeferCleanup(func() {
			Expect(netlink.AddrDel(loopback, seedLoopbackAddr)).To(Succeed())
		})

		// Launch controller
		controllerCfg := config.DefaultTunnelControllerConfig()
		c = NewController(ptr.To(controllerCfg))
		ctrl := c
		// run controller in background
		DeferCleanup(func() {
			ctrl.Stop() // stop the controller
		})
		go func() {
			// Run may block; we ignore returned error for the test run
			_ = ctrl.Run(ctx, log)
		}()
		// Wait until this controller listens. A controller stopped by a previous spec can still hold the
		// socket until its read deadline expires, then Run retries listening.
		Eventually(func() string {
			return logBuf.String()
		}, "20s", "100ms").Should(ContainSubstring("server listening"))
	})

	It("listens for UDP6 and registers kube-apiserver", func() {
		send(seedAddr.IP, "10.0.0.5")

		// eventually the controller should have an entry for this kube-apiserver, keyed by its source address
		Eventually(func(g Gomega) {
			c.lock.Lock()
			defer c.lock.Unlock()
			g.Expect(c.kubeApiservers).To(HaveKey(seedAddr.IP.String()))
		}, "3s", "100ms").Should(Succeed())
	})

	It("rejects packets from a source outside the seed range", func() {
		// the shoot client address is not in the seed range
		send(shootAddr.IP, "10.0.0.5")

		Eventually(func() string {
			return logBuf.String()
		}, "3s", "100ms").Should(ContainSubstring("invalid packet"))

		c.lock.Lock()
		defer c.lock.Unlock()
		Expect(c.kubeApiservers).To(BeEmpty())
	})

	It("rejects a new kube-apiserver when the limit is reached", func() {
		c.lock.Lock()
		c.maxKubeApiservers = 1
		c.lock.Unlock()

		// a second seed client address, also on the loopback device
		otherSeedAddr := network.BondingSeedClientAddress(cfg.VPNNetwork.ToIPNet(), "kube-apiserver-1")
		loopback, err := netlink.LinkByName("lo")
		Expect(err).NotTo(HaveOccurred())
		otherLoopbackAddr := &netlink.Addr{IPNet: &net.IPNet{IP: otherSeedAddr.IP, Mask: net.CIDRMask(128, 128)}, Flags: unix.IFA_F_NODAD}
		Expect(netlink.AddrAdd(loopback, otherLoopbackAddr)).To(Succeed())
		DeferCleanup(func() {
			Expect(netlink.AddrDel(loopback, otherLoopbackAddr)).To(Succeed())
		})

		send(seedAddr.IP, "10.0.0.5")
		Eventually(func(g Gomega) {
			c.lock.Lock()
			defer c.lock.Unlock()
			g.Expect(c.kubeApiservers).To(HaveKey(seedAddr.IP.String()))
		}, "3s", "100ms").Should(Succeed())

		send(otherSeedAddr.IP, "10.0.0.6")
		Eventually(func() string {
			return logBuf.String()
		}, "3s", "100ms").Should(ContainSubstring("kube-apiserver limit reached"))

		c.lock.Lock()
		defer c.lock.Unlock()
		Expect(c.kubeApiservers).To(HaveLen(1))
		Expect(c.kubeApiservers).To(HaveKey(seedAddr.IP.String()))
	})

	It("triggers a timeout when no udp packets arrive", func() {
		// wait for longer than the controller's read deadline
		time.Sleep(constants.TunnelControllerUpdateTimeout + 1*time.Second)

		// eventually the log should contain a timeout error
		Eventually(func() string {
			return logBuf.String()
		}, "10s", "500ms").Should(ContainSubstring("i/o timeout"))
	})

})
