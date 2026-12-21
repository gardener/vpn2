// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/vishvananda/netlink"
	"k8s.io/utils/ptr"

	"github.com/gardener/vpn2/pkg/config"
	"github.com/gardener/vpn2/pkg/constants"
	"github.com/gardener/vpn2/pkg/network"
)

const (
	tunnelControllerPort   = 5400
	maxKubeApiservers      = 64
	cleanUpPeriod          = 15 * time.Minute
	creationFailureBackoff = 30 * time.Second
	expirationDuration     = 10 * time.Minute
	retriesToListen        = 30
	retryListenWait        = 500 * time.Millisecond
	logThrottleInterval    = 30 * time.Second
)

// NewController creates a new tunnel controller server.
func NewController(cfg *config.TunnelController) *Controller {
	return &Controller{
		config:            cfg,
		kubeApiservers:    map[string]*kubeApiserverData{},
		nextClean:         time.Now().Add(cleanUpPeriod),
		maxKubeApiservers: maxKubeApiservers,
	}
}

type kubeApiserverData struct {
	lock                sync.Mutex
	log                 logr.Logger
	podIP               net.IP
	localAddr           net.IP
	remoteAddr          net.IP
	lastSeen            time.Time
	creationComplete    bool
	lastCreationFailed  *time.Time
	creationFailedCount int
	lastError           error
}

func (d *kubeApiserverData) setLastSeen() {
	d.lock.Lock()
	defer d.lock.Unlock()
	d.lastSeen = time.Now()
}

func (d *kubeApiserverData) needsUpdate(podIP net.IP) bool {
	d.lock.Lock()
	defer d.lock.Unlock()

	if !d.podIP.Equal(podIP) {
		// The bond address is derived from the pod name, and a pod keeps its IP for its lifetime.
		// A different pod IP therefore means two kube-apiserver pods share this address, because
		// their pod names have the same hash (see network.BondingSeedClientAddress).
		d.log.Error(errors.New("bond address conflict"), "pod IP changed, delete one of the kube-apiserver pods",
			"remoteAddr", d.remoteAddr, "old", d.podIP, "new", podIP)
		return true
	}
	if d.creationComplete {
		return false
	} else if d.lastCreationFailed != nil {
		// if creation of tunnel device or update of route failed, retry again only after a backoff
		return time.Since(*d.lastCreationFailed) > creationFailureBackoff
	}
	return true
}

func (d *kubeApiserverData) update(podIP net.IP) {
	d.lock.Lock()
	defer d.lock.Unlock()

	d.podIP = podIP
	name := d.linkName()
	if err := network.DeleteLinkByName(name); err != nil {
		d._setFailed(fmt.Errorf("failed to delete link %s: %w", name, err))
		return
	}

	if err := network.CreateTunnel(name, d.localAddr, d.remoteAddr); err != nil {
		d._setFailed(fmt.Errorf("failed to create tunnel device %s: %w", name, err))
		return
	}
	d.log.Info("tunnel device created", "name", name)

	link, err := netlink.LinkByName(name)
	if err != nil {
		d._setFailed(fmt.Errorf("failed to get link %s: %w", name, err))
		return
	}

	// d.podIP is a validated host address, see admitPacket: 4 bytes for IPv4 and
	// 16 bytes for IPv6, so its length gives the host route prefix.
	ip := d.podIP
	if err := network.ReplaceRoute(d.log, &net.IPNet{IP: ip, Mask: net.CIDRMask(len(ip)*8, len(ip)*8)}, link); err != nil {
		d._setFailed(fmt.Errorf("failed to replace route %s: %w", name, err))
		return
	}

	d.creationComplete = true
	d.lastError = nil
	d.lastCreationFailed = nil
	d.creationFailedCount = 0
}

func (d *kubeApiserverData) delete() {
	d.lock.Lock()
	defer d.lock.Unlock()

	name := d.linkName()
	if err := network.DeleteLinkByName(name); err != nil {
		d.log.Error(err, "failed to delete old tunnel device", "name", name)
	} else {
		d.log.Info("tunnel device deleted", "name", name)
	}
}

func (d *kubeApiserverData) linkName() string {
	// The link name must be unique per remote address. Remote addresses are in
	// the seed client /96 (see admitPacket), so they differ only in the last
	// four bytes, which are encoded in full. The name must start with
	// constants.BondDevice to match the "bond0+" iptables rules (see
	// vpn_client.SetIPTableRules), and must be 15 characters or less in Linux.
	return fmt.Sprintf("%s-%x", constants.BondDevice, []byte(d.remoteAddr[len(d.remoteAddr)-4:]))
}

func (d *kubeApiserverData) _setFailed(err error) {
	d.lastCreationFailed = ptr.To(time.Now())
	d.creationFailedCount++
	d.lastError = err
	d.log.Error(err, "failed to update tunnel controller")
}

func (d *kubeApiserverData) isOutdated() bool {
	d.lock.Lock()
	defer d.lock.Unlock()
	return time.Since(d.lastSeen) > expirationDuration
}

// Controller is a server receiving UDP requests to create ipv6tnl devices.
type Controller struct {
	config            *config.TunnelController
	lock              sync.Mutex
	kubeApiservers    map[string]*kubeApiserverData
	maxKubeApiservers int
	nextClean         time.Time
	running           bool
}

// logThrottle helps rate-limit log entries so that at most one is logged per
// interval. Use the allow method to determine whether logging is allowed at a
// given time
type logThrottle struct {
	interval   time.Duration
	last       time.Time
	suppressed int
}

// allow reports whether an entry may be logged at time now. If ok is false,
// the entry should be dropped and suppressed is the number of entries dropped
// since the last logged one, including this one. If ok is true, suppressed is
// the number of entries dropped since the previous logged one.
func (t *logThrottle) allow(now time.Time) (suppressed int, ok bool) {
	if t.last.IsZero() || now.Sub(t.last) >= t.interval {
		suppressed := t.suppressed
		t.last = now
		t.suppressed = 0
		return suppressed, true
	}
	t.suppressed++
	return t.suppressed, false
}

// Run runs the tunnel controller
func (c *Controller) Run(ctx context.Context, log logr.Logger) error {
	localBondAddr, seedSubnet, err := c.resolveAddresses()
	if err != nil {
		return err
	}

	admissionFailureThrottle := &logThrottle{interval: logThrottleInterval}
	registrationFailureThrottle := &logThrottle{interval: logThrottleInterval}

	wd, err := NewWatchdog(log, c.config.WatchdogWindowSize, c.config.WatchdogThreshold, c.config.WatchdogCooldown, c.config.WatchdogCooldown, func() error {
		return c.restartVPNClients(log)
	})
	if err != nil {
		return err
	}

	conn, err := listen(log, localBondAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	log.Info("server listening for UDP6 packages on IP of bond device", "address", localBondAddr.String())
	c.setRunning(true)

	buffer := make([]byte, 1024)
	for {
		if ctx.Err() != nil {
			c.Stop()
		}
		if !c.isRunning() {
			log.Info("stopping tunnel controller")
			return nil
		}
		_ = conn.SetReadDeadline(time.Now().Add(constants.TunnelControllerUpdateTimeout))
		n, clientAddr, err := conn.ReadFromUDP(buffer)
		if err != nil {
			log.Error(err, "reading from UDP failed")
			if err := wd.Fail(); err != nil {
				log.Error(err, "watchdog failure (fail)")
			}
			continue
		}

		podIP, err := admitPacket(clientAddr.IP, buffer[:n], seedSubnet)
		if err != nil {
			if suppressed, allow := admissionFailureThrottle.allow(time.Now()); allow {
				log.Error(err, "invalid packet", "suppressed", suppressed)
			}
			continue
		}

		if err := wd.Succeed(); err != nil {
			log.Error(err, "watchdog failure (succeed)")
		}

		data, err := c.register(log, localBondAddr.IP, clientAddr.IP, podIP)
		if err != nil {
			suppressed, allow := registrationFailureThrottle.allow(time.Now())
			if allow {
				log.Error(err, "apiserver not registered",
					"remoteAddr", clientAddr.IP,
					"podIP", podIP,
					"suppressed", suppressed,
				)
			}
			continue
		}

		data.setLastSeen()
		if data.needsUpdate(podIP) {
			go data.update(podIP)
		}
		if time.Now().After(c.nextClean) {
			c.nextClean = time.Now().Add(cleanUpPeriod)
			go c.clean()
		}
	}
}

// resolveAddresses returns the address the controller listens on (the first
// address of the bond device, on tunnelControllerPort) and the seed client
// subnet derived from the configured VPN network.
func (c *Controller) resolveAddresses() (localBondAddr *net.UDPAddr, seedSubnet *net.IPNet, err error) {
	ips, err := network.GetLinkIPAddressesByName(constants.BondDevice, network.ScopeUniverse)
	if err != nil {
		return nil, nil, err
	}
	if len(ips) == 0 {
		return nil, nil, fmt.Errorf("no IP addresses found for %s", constants.BondDevice)
	}
	if len(ips[0]) != 16 {
		return nil, nil, fmt.Errorf("expected ipv6 address for %s, got %s", constants.BondDevice, ips[0])
	}
	localBondAddr = &net.UDPAddr{
		IP:   ips[0],
		Port: tunnelControllerPort,
	}
	if len(c.config.VPNNetwork.IP) == 0 {
		return nil, nil, fmt.Errorf("VPNNetwork not configured")
	}
	seedSubnet = network.BondingSeedClientSubnet(c.config.VPNNetwork.ToIPNet())
	return localBondAddr, seedSubnet, nil
}

// restartVPNClients asks every HA VPN client to restart by sending SIGHUP
// through its management port. It is the action of the watchdog.
func (c *Controller) restartVPNClients(log logr.Logger) error {
	for clientIndex := range c.config.HAVPNClients {
		endpoint := fmt.Sprintf("127.0.0.1:%d", constants.ManagementPort+clientIndex)
		log.Info("watchdog triggered: restarting vpn-shoot-client", "clientIndex", clientIndex, "endpoint", endpoint)
		conn, err := net.Dial("tcp", endpoint)
		if err != nil {
			return err
		}
		_, err = conn.Write([]byte("signal SIGHUP\n"))
		if err != nil {
			_ = conn.Close()
			return err
		}
		_ = conn.Close()
	}
	return nil
}

// listen opens the UDP6 socket on addr. It tries up to retriesToListen times,
// retryListenWait apart, and returns the last error with details about addr.
func listen(log logr.Logger, addr *net.UDPAddr) (*net.UDPConn, error) {
	var err error
	for i := range retriesToListen {
		if i > 0 {
			time.Sleep(retryListenWait)
		}
		var conn *net.UDPConn
		conn, err = net.ListenUDP("udp6", addr)
		if err == nil {
			return conn, nil
		}
		log.Error(enrichListenError(addr, err), "listening for UDP6 failed", "attempt", i+1)
	}
	return nil, enrichListenError(addr, err)
}

// enrichListenError wraps listenError with the address and the flags it has on
// the bond device, to help diagnose why listening failed.
func enrichListenError(addr *net.UDPAddr, listenError error) error {
	var ipFlags string
	ipAddr, err := network.GetLinkIPAddrForIP(constants.BondDevice, addr.IP)
	if err != nil {
		ipFlags = fmt.Errorf("getting link IP address failed: %w", err).Error()
	} else {
		ipFlags = network.IPAddrFlagsToString(ipAddr.Flags)
	}
	return fmt.Errorf("error listening on UDP: %w (ip: %s %s)", listenError, addr, ipFlags)
}

// register returns the entry for remoteAddr, creating it if it doesn't exist.
// It returns an error if remoteAddr is new and the limit is reached.
func (c *Controller) register(log logr.Logger, localAddr, remoteAddr, podIP net.IP) (*kubeApiserverData, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	key := remoteAddr.String()
	if data := c.kubeApiservers[key]; data != nil {
		return data, nil
	}
	if len(c.kubeApiservers) >= c.maxKubeApiservers {
		return nil, fmt.Errorf("kube-apiserver limit reached (%d)", c.maxKubeApiservers)
	}
	data := &kubeApiserverData{
		log:        log,
		localAddr:  localAddr,
		remoteAddr: remoteAddr,
		podIP:      podIP,
	}
	data.setLastSeen()
	c.kubeApiservers[key] = data
	log.Info("new kube-apiserver", "remoteAddr", remoteAddr, "podIP", podIP)
	return data, nil
}

func (c *Controller) clean() {
	c.lock.Lock()
	defer c.lock.Unlock()
	for key, data := range c.kubeApiservers {
		if data.isOutdated() {
			delete(c.kubeApiservers, key)
			data.delete()
		}
	}
}

func (c *Controller) setRunning(running bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.running = running
}

func (c *Controller) isRunning() bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.running
}

// Stop stops the tunnel controller
func (c *Controller) Stop() {
	c.setRunning(false)
}

// admitPacket reports whether a packet received by the controller is valid.
// A packet is admitted if:
//   - sourceIP is in the seed range of the VPN bond devices, and
//   - payload is a single global unicast IP address, the pod IP of the sender.
//
// seedSubnet is the seed range of the bond devices.
// On success it returns the pod IP from the payload, an IPv4 address in its
// 4-byte form and an IPv6 address in its 16-byte form. Otherwise podIP is nil
// and err says which check failed.
func admitPacket(sourceIP net.IP, payload []byte, seedSubnet *net.IPNet) (podIP net.IP, err error) {
	const maxIPLen = 39 // typically 45, but we do not expect v4mapped
	if !seedSubnet.Contains(sourceIP) {
		return nil, fmt.Errorf("%s is not in the seedSubnet range %s", sourceIP, seedSubnet)
	}
	if len(payload) > maxIPLen {
		return nil, fmt.Errorf("payload length %d exceeds max ip length", len(payload))
	}
	ip := net.ParseIP(string(payload))
	if ip == nil {
		return nil, fmt.Errorf("not valid ip") // payload from untrusted source not printed
	}
	if !ip.IsGlobalUnicast() {
		return nil, fmt.Errorf("%s is not a global unicast ip", ip)
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		ip = ipv4
	}
	return ip, nil
}
