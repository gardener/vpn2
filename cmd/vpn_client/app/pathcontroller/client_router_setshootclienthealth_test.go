// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package pathcontroller

import (
	"errors"
	"net/netip"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gardener/vpn2/pkg/config"
	"github.com/gardener/vpn2/pkg/constants"
	"github.com/gardener/vpn2/pkg/network"
)

// makeClients returns n netip.Addr values derived from the DefaultVPNNetwork, one per shoot
// client index, mirroring how setupRouting receives them in production.
func makeClients(n int) []netip.Addr {
	ips := network.AllBondingShootClientIPs(config.DefaultVPNNetwork().ToIPNet(), n)
	addrs := make([]netip.Addr, n)
	for i, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			panic("invalid IP from AllBondingShootClientIPs")
		}
		addrs[i] = addr.Unmap()
	}
	return addrs
}

// ownMark returns the initial/canonical mark for client at position index.
func ownMark(index int) int {
	return constants.FwmarkBase + index
}

// newTestRouter builds a netlinkRouter with health and marks pre-initialised to the
// all-healthy steady state, with replaceMarkFn stubbed out (no iptables needed).
func newTestRouter(clients []netip.Addr) *netlinkRouter {
	health := make(map[netip.Addr]bool, len(clients))
	marks := make(map[netip.Addr]int, len(clients))
	for i, ip := range clients {
		health[ip] = true
		marks[ip] = ownMark(i)
	}
	return &netlinkRouter{
		clients:       clients,
		health:        health,
		marks:         marks,
		replaceMarkFn: func(_ logr.Logger, _, _, _ int) error { return nil },
		log:           logr.Discard(),
	}
}

// assertSteadyState checks every client is healthy with its own mark.
func assertSteadyState(r *netlinkRouter, clients []netip.Addr) {
	GinkgoHelper()
	for i, ip := range clients {
		Expect(r.health[ip]).To(BeTrue(), "client %d should be healthy", i)
		Expect(r.marks[ip]).To(Equal(ownMark(i)), "client %d should have its own mark", i)
	}
}

// assertMarkPointsToHealthyClient verifies that ip's current mark belongs to a healthy client.
func assertMarkPointsToHealthyClient(r *netlinkRouter, clients []netip.Addr, ip netip.Addr) {
	GinkgoHelper()
	mark := r.marks[ip]
	for i, c := range clients {
		if ownMark(i) == mark {
			Expect(r.health[c]).To(BeTrue(),
				"mark %d (client %d) set on %s but that client is not healthy", mark, i, ip)
			return
		}
	}
	Expect(false).To(BeTrue(), "mark %d set on %s does not belong to any client", mark, ip)
}

// assertUnhealthyClientsAreRouted verifies every unhealthy client's mark points to a healthy client.
func assertUnhealthyClientsAreRouted(r *netlinkRouter, clients []netip.Addr) {
	GinkgoHelper()
	for _, ip := range clients {
		if !r.health[ip] {
			assertMarkPointsToHealthyClient(r, clients, ip)
		}
	}
}

// failClient calls setShootClientHealth(false) and asserts it succeeds.
func failClient(r *netlinkRouter, ip netip.Addr, clients []netip.Addr) {
	GinkgoHelper()
	Expect(r.setShootClientHealth(ip, false, clients)).To(Succeed())
}

// recoverClient calls setShootClientHealth(true) and asserts it succeeds.
func recoverClient(r *netlinkRouter, ip netip.Addr, clients []netip.Addr) {
	GinkgoHelper()
	Expect(r.setShootClientHealth(ip, true, clients)).To(Succeed())
}

// newTestRouterWithMarkFn is like newTestRouter but lets the caller supply the replaceMarkFn.
func newTestRouterWithMarkFn(clients []netip.Addr, fn func(logr.Logger, int, int, int) error) *netlinkRouter {
	r := newTestRouter(clients)
	r.replaceMarkFn = fn
	return r
}

var _ = Describe("#netlinkRouter setShootClientHealth", func() {
	Describe("N=2 clients", func() {
		var (
			clients []netip.Addr
			r       *netlinkRouter
		)
		BeforeEach(func() {
			clients = makeClients(2)
			r = newTestRouter(clients)
		})

		It("steady state: all clients have their own marks", func() {
			assertSteadyState(r, clients)
		})

		It("client 0 fails: its mark redirects to client 1, client 1 unaffected", func() {
			failClient(r, clients[0], clients)
			Expect(r.health[clients[0]]).To(BeFalse())
			Expect(r.marks[clients[0]]).To(Equal(ownMark(1)))
			Expect(r.marks[clients[1]]).To(Equal(ownMark(1)), "client 1 mark unchanged")
		})

		It("client 1 fails: its mark redirects to client 0, client 0 unaffected", func() {
			failClient(r, clients[1], clients)
			Expect(r.health[clients[1]]).To(BeFalse())
			Expect(r.marks[clients[1]]).To(Equal(ownMark(0)))
			Expect(r.marks[clients[0]]).To(Equal(ownMark(0)), "client 0 mark unchanged")
		})

		It("client 0 fails then recovers: steady state", func() {
			failClient(r, clients[0], clients)
			recoverClient(r, clients[0], clients)
			assertSteadyState(r, clients)
		})

		It("client 1 fails then recovers: steady state", func() {
			failClient(r, clients[1], clients)
			recoverClient(r, clients[1], clients)
			assertSteadyState(r, clients)
		})

		It("recovery only restores the recovering client, leaves others untouched", func() {
			failClient(r, clients[0], clients)
			mark1Before := r.marks[clients[1]]
			recoverClient(r, clients[0], clients)
			Expect(r.marks[clients[0]]).To(Equal(ownMark(0)))
			Expect(r.marks[clients[1]]).To(Equal(mark1Before))
		})

		It("client 0 fails, client 1 fails (guard fires): marks unchanged after guard", func() {
			failClient(r, clients[0], clients)
			marksAfterFirst := map[netip.Addr]int{clients[0]: r.marks[clients[0]], clients[1]: r.marks[clients[1]]}
			Expect(r.setShootClientHealth(clients[1], false, clients)).To(Succeed())
			Expect(r.marks[clients[0]]).To(Equal(marksAfterFirst[clients[0]]))
			Expect(r.marks[clients[1]]).To(Equal(marksAfterFirst[clients[1]]))
		})

		It("client 1 fails, client 0 fails (guard fires): marks unchanged after guard", func() {
			failClient(r, clients[1], clients)
			marksAfterFirst := map[netip.Addr]int{clients[0]: r.marks[clients[0]], clients[1]: r.marks[clients[1]]}
			Expect(r.setShootClientHealth(clients[0], false, clients)).To(Succeed())
			Expect(r.marks[clients[0]]).To(Equal(marksAfterFirst[clients[0]]))
			Expect(r.marks[clients[1]]).To(Equal(marksAfterFirst[clients[1]]))
		})
	})

	Describe("N=3 clients", func() {
		var (
			clients []netip.Addr
			r       *netlinkRouter
		)
		BeforeEach(func() {
			clients = makeClients(3)
			r = newTestRouter(clients)
		})

		It("steady state: all clients have their own marks", func() {
			assertSteadyState(r, clients)
		})

		DescribeTable("single client fails: its mark points to a healthy client, others unaffected",
			func(failIdx int) {
				failClient(r, clients[failIdx], clients)
				Expect(r.health[clients[failIdx]]).To(BeFalse())
				assertMarkPointsToHealthyClient(r, clients, clients[failIdx])
				for i, ip := range clients {
					if i != failIdx {
						Expect(r.health[ip]).To(BeTrue())
						Expect(r.marks[ip]).To(Equal(ownMark(i)), "unaffected client %d mark unchanged", i)
					}
				}
			},
			Entry("client 0", 0),
			Entry("client 1", 1),
			Entry("client 2", 2),
		)

		DescribeTable("single client fails then recovers: steady state",
			func(failIdx int) {
				failClient(r, clients[failIdx], clients)
				recoverClient(r, clients[failIdx], clients)
				assertSteadyState(r, clients)
			},
			Entry("client 0", 0),
			Entry("client 1", 1),
			Entry("client 2", 2),
		)

		It("recovery only restores the recovering client, leaves others untouched", func() {
			failClient(r, clients[0], clients)
			failClient(r, clients[2], clients)
			mark2Before := r.marks[clients[2]]
			recoverClient(r, clients[0], clients)
			Expect(r.marks[clients[0]]).To(Equal(ownMark(0)))
			Expect(r.marks[clients[2]]).To(Equal(mark2Before), "client 2 mark must not change when client 0 recovers")
		})

		It("client 0 fails, then client 1 fails (cascade): both end up pointing to client 2 (only survivor)", func() {
			// client 0 fails first; clients 1 and 2 are healthy so client 0 picks one randomly
			failClient(r, clients[0], clients)
			assertMarkPointsToHealthyClient(r, clients, clients[0])
			// client 1 fails. Now only client 2 is healthy.
			// marks[0] may or may not equal ownMark(1); either way, after client 1 fails:
			// - client 1's rule → client 2 (only survivor)
			// - client 0's rule → client 2 if it was pointing at ownMark(1), unchanged otherwise
			failClient(r, clients[1], clients)
			Expect(r.health[clients[2]]).To(BeTrue())
			Expect(r.marks[clients[1]]).To(Equal(ownMark(2)))
			assertMarkPointsToHealthyClient(r, clients, clients[0])
		})

		It("cascade: client 1 fails first pointing to client 0's mark, then client 0 fails — client 1 cascades to client 2", func() {
			// Seed the router so client 1's mark is deterministically ownMark(0) before client 0 fails.
			r.marks[clients[1]] = ownMark(0)
			r.health[clients[1]] = false
			// Now client 0 fails. Client 1 is unhealthy and marks[1]==ownMark(0), so it must cascade.
			failClient(r, clients[0], clients)
			Expect(r.health[clients[0]]).To(BeFalse())
			Expect(r.health[clients[2]]).To(BeTrue())
			// Both must now point to client 2 — the only survivor.
			Expect(r.marks[clients[0]]).To(Equal(ownMark(2)))
			Expect(r.marks[clients[1]]).To(Equal(ownMark(2)))
		})

		It("cascade: client 1 is unhealthy pointing elsewhere, client 0 fails — client 1 not cascaded", func() {
			// Client 1 is unhealthy but its mark already points to client 2 (not ownMark(0)).
			r.marks[clients[1]] = ownMark(2)
			r.health[clients[1]] = false
			mark1Before := r.marks[clients[1]]
			failClient(r, clients[0], clients)
			// Client 1's mark must not change — it wasn't pointing at the failed client's own mark.
			Expect(r.marks[clients[1]]).To(Equal(mark1Before))
			assertUnhealthyClientsAreRouted(r, clients)
		})

		It("three clients fail in sequence: third is guarded, marks unchanged after guard", func() {
			failClient(r, clients[0], clients)
			failClient(r, clients[1], clients)
			marksSnapshot := map[netip.Addr]int{}
			for _, ip := range clients {
				marksSnapshot[ip] = r.marks[ip]
			}
			Expect(r.setShootClientHealth(clients[2], false, clients)).To(Succeed())
			for _, ip := range clients {
				Expect(r.marks[ip]).To(Equal(marksSnapshot[ip]))
			}
		})

		It("two fail, both recover FIFO: steady state", func() {
			failClient(r, clients[0], clients)
			failClient(r, clients[2], clients)
			recoverClient(r, clients[0], clients)
			recoverClient(r, clients[2], clients)
			assertSteadyState(r, clients)
		})

		It("two fail, both recover LIFO: steady state", func() {
			failClient(r, clients[0], clients)
			failClient(r, clients[2], clients)
			recoverClient(r, clients[2], clients)
			recoverClient(r, clients[0], clients)
			assertSteadyState(r, clients)
		})

		It("fail, recover, fail again: ends routed", func() {
			failClient(r, clients[1], clients)
			recoverClient(r, clients[1], clients)
			failClient(r, clients[1], clients)
			assertUnhealthyClientsAreRouted(r, clients)
		})
	})

	Describe("N=5 clients", func() {
		var (
			clients []netip.Addr
			r       *netlinkRouter
		)
		BeforeEach(func() {
			clients = makeClients(5)
			r = newTestRouter(clients)
		})

		It("steady state: all clients have their own marks", func() {
			assertSteadyState(r, clients)
		})

		DescribeTable("every individual client can fail and recover independently",
			func(failIdx int) {
				failClient(r, clients[failIdx], clients)
				assertMarkPointsToHealthyClient(r, clients, clients[failIdx])
				recoverClient(r, clients[failIdx], clients)
				assertSteadyState(r, clients)
			},
			Entry("client 0", 0),
			Entry("client 1", 1),
			Entry("client 2", 2),
			Entry("client 3", 3),
			Entry("client 4", 4),
		)

		It("four fail in sequence, each step leaves all unhealthy clients routed", func() {
			for _, failIdx := range []int{0, 2, 1, 3} {
				failClient(r, clients[failIdx], clients)
				assertUnhealthyClientsAreRouted(r, clients)
			}
			// client 4 is last healthy — guard fires, no marks change
			marksSnapshot := map[netip.Addr]int{}
			for _, ip := range clients {
				marksSnapshot[ip] = r.marks[ip]
			}
			Expect(r.setShootClientHealth(clients[4], false, clients)).To(Succeed())
			for _, ip := range clients {
				Expect(r.marks[ip]).To(Equal(marksSnapshot[ip]))
			}
		})

		It("recovery only restores the recovering client", func() {
			for _, i := range []int{0, 1, 2, 3} {
				failClient(r, clients[i], clients)
			}
			marksOfOthers := map[netip.Addr]int{}
			for _, i := range []int{1, 2, 3} {
				marksOfOthers[clients[i]] = r.marks[clients[i]]
			}
			recoverClient(r, clients[0], clients)
			Expect(r.marks[clients[0]]).To(Equal(ownMark(0)))
			for _, i := range []int{1, 2, 3} {
				Expect(r.marks[clients[i]]).To(Equal(marksOfOthers[clients[i]]),
					"client %d mark must not change when client 0 recovers", i)
			}
		})

		It("fail 0,1,2,3 then recover all LIFO: steady state", func() {
			for _, i := range []int{0, 1, 2, 3} {
				failClient(r, clients[i], clients)
			}
			for _, i := range []int{3, 2, 1, 0} {
				recoverClient(r, clients[i], clients)
			}
			assertSteadyState(r, clients)
		})

		It("fail 0,1,2,3 then recover all FIFO: steady state", func() {
			for _, i := range []int{0, 1, 2, 3} {
				failClient(r, clients[i], clients)
			}
			for _, i := range []int{0, 1, 2, 3} {
				recoverClient(r, clients[i], clients)
			}
			assertSteadyState(r, clients)
		})

		It("interleaved fail/recover: always routed, ends in steady state", func() {
			failClient(r, clients[0], clients)
			assertUnhealthyClientsAreRouted(r, clients)
			failClient(r, clients[2], clients)
			assertUnhealthyClientsAreRouted(r, clients)
			recoverClient(r, clients[0], clients)
			assertUnhealthyClientsAreRouted(r, clients)
			failClient(r, clients[4], clients)
			assertUnhealthyClientsAreRouted(r, clients)
			recoverClient(r, clients[2], clients)
			assertUnhealthyClientsAreRouted(r, clients)
			recoverClient(r, clients[4], clients)
			assertSteadyState(r, clients)
		})
	})

	Describe("iptables error handling: health state not updated on failure", func() {
		var clients []netip.Addr
		markErr := errors.New("iptables error")

		BeforeEach(func() {
			clients = makeClients(2)
		})

		It("failover: health and marks are unchanged when replaceMarkFn fails", func() {
			r := newTestRouterWithMarkFn(clients, func(_ logr.Logger, _, _, _ int) error {
				return markErr
			})
			healthBefore := map[netip.Addr]bool{clients[0]: r.health[clients[0]], clients[1]: r.health[clients[1]]}
			marksBefore := map[netip.Addr]int{clients[0]: r.marks[clients[0]], clients[1]: r.marks[clients[1]]}

			err := r.setShootClientHealth(clients[0], false, clients)

			Expect(err).To(MatchError(markErr))
			Expect(r.health[clients[0]]).To(Equal(healthBefore[clients[0]]), "health must not change on iptables error")
			Expect(r.health[clients[1]]).To(Equal(healthBefore[clients[1]]))
			Expect(r.marks[clients[0]]).To(Equal(marksBefore[clients[0]]), "mark must not change on iptables error")
			Expect(r.marks[clients[1]]).To(Equal(marksBefore[clients[1]]))
		})

		It("failback: health and marks are unchanged when replaceMarkFn fails", func() {
			// Start with client 0 already failed so we can test a failing recovery.
			r := newTestRouterWithMarkFn(clients, func(_ logr.Logger, _, _, _ int) error { return nil })
			Expect(r.setShootClientHealth(clients[0], false, clients)).To(Succeed())

			// Now make replaceMarkFn fail for the recovery attempt.
			r.replaceMarkFn = func(_ logr.Logger, _, _, _ int) error { return markErr }
			healthBefore := map[netip.Addr]bool{clients[0]: r.health[clients[0]], clients[1]: r.health[clients[1]]}
			marksBefore := map[netip.Addr]int{clients[0]: r.marks[clients[0]], clients[1]: r.marks[clients[1]]}

			err := r.setShootClientHealth(clients[0], true, clients)

			Expect(err).To(MatchError(markErr))
			Expect(r.health[clients[0]]).To(Equal(healthBefore[clients[0]]), "health must not change on iptables error")
			Expect(r.marks[clients[0]]).To(Equal(marksBefore[clients[0]]), "mark must not change on iptables error")
		})

		It("cascade error: failing client's health stays unhealthy even when cascade replaceMarkFn fails", func() {
			// N=3: client 1 is already unhealthy pointing at ownMark(0).
			// client 0 fails: its own redirect succeeds, but the cascade redirect of client 1 fails.
			// client 0 must remain unhealthy (health=false), not rolled back to healthy.
			clients3 := makeClients(3)
			callCount := 0
			r := newTestRouterWithMarkFn(clients3, func(_ logr.Logger, _, _, _ int) error {
				callCount++
				if callCount > 1 {
					return markErr // fail the cascade call
				}
				return nil
			})
			// Seed client 1 as already unhealthy pointing at client 0's mark so it qualifies for cascade.
			r.health[clients3[1]] = false
			r.marks[clients3[1]] = ownMark(0)

			err := r.setShootClientHealth(clients3[0], false, clients3)

			Expect(err).To(MatchError(markErr))
			// client 0's own redirect succeeded before the cascade error, so its health must stay false.
			Expect(r.health[clients3[0]]).To(BeFalse(), "client 0 health must remain false after its own redirect succeeded")
			// client 0's mark was updated by the successful first call.
			Expect(r.marks[clients3[0]]).NotTo(Equal(ownMark(0)), "client 0 mark must reflect the successful redirect")
		})
	})
})
