/*
Copyright 2026 jr42.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package prefix

import (
	"net/netip"
	"testing"
	"time"

	"github.com/mdlayher/ndp"
)

const (
	raOldPrefix = "2001:db8:1::"
	raNewPrefix = "2001:db8:2::"
	raULAPrefix = "fd00:1::"
)

func pio(addr string, preferred time.Duration) ndp.Option {
	return &ndp.PrefixInformation{
		Prefix: netip.MustParseAddr(addr), PrefixLength: 64, OnLink: true,
		ValidLifetime: 2 * time.Hour, PreferredLifetime: preferred,
	}
}

// While renumbering, a router advertises the outgoing prefix with a preferred
// lifetime of zero (RFC 4862 section 5.5.4: deprecated, not for new use) next to
// its replacement, in either order and possibly in separate advertisements.
func TestRAReceiverPrefersNonDeprecatedPrefix(t *testing.T) {
	const live = time.Hour

	tests := []struct {
		name     string
		allowULA bool
		ras      [][]ndp.Option
		want     string
	}{
		{name: "deprecated listed first", want: raNewPrefix,
			ras: [][]ndp.Option{{pio(raOldPrefix, 0), pio(raNewPrefix, live)}}},
		{name: "deprecated listed last", want: raNewPrefix,
			ras: [][]ndp.Option{{pio(raNewPrefix, live), pio(raOldPrefix, 0)}}},
		{name: "deprecation moves off the held prefix", want: raNewPrefix,
			ras: [][]ndp.Option{{pio(raOldPrefix, live)}, {pio(raOldPrefix, 0), pio(raNewPrefix, live)}}},
		{name: "a lone deprecated prefix is still used", want: raOldPrefix,
			ras: [][]ndp.Option{{pio(raOldPrefix, 0)}}},
		{name: "the held prefix stays when it is deprecated without a replacement", want: raOldPrefix,
			ras: [][]ndp.Option{{pio(raOldPrefix, live)}, {pio(raOldPrefix, 0)}}},
		{name: "a separate advertisement for the deprecated prefix does not switch back", want: raNewPrefix,
			ras: [][]ndp.Option{{pio(raNewPrefix, live)}, {pio(raOldPrefix, 0)}}},
		{name: "a preferred global prefix still beats a preferred unique-local one", want: raNewPrefix, allowULA: true,
			ras: [][]ndp.Option{{pio(raULAPrefix, live), pio(raNewPrefix, live)}}},
		{name: "the first of two preferred prefixes still wins", want: raOldPrefix,
			ras: [][]ndp.Option{{pio(raOldPrefix, live), pio(raNewPrefix, live)}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := DefaultRAPolicy()
			policy.RequireGlobalUnicast = !tt.allowULA
			r := NewRAReceiverWithPolicy("eth0", policy)
			for _, options := range tt.ras {
				r.handleRouterAdvertisement(&ndp.RouterAdvertisement{Options: options})
			}
			got := r.CurrentPrefix()
			if got == nil {
				t.Fatal("no prefix selected")
			}
			if got.Network.Addr().String() != tt.want {
				t.Errorf("selected %s, want %s", got.Network, tt.want)
			}
		})
	}
}

// Once the held lease has run out, a deprecated prefix is better than none, even
// before the periodic expiry check has cleared the old one.
func TestRAReceiverAcceptsDeprecatedPrefixAfterHeldLeaseExpired(t *testing.T) {
	r := NewRAReceiver("eth0")
	r.handleRouterAdvertisement(&ndp.RouterAdvertisement{Options: []ndp.Option{pio(raNewPrefix, time.Hour)}})
	r.currentPrefix.ReceivedAt = time.Now().Add(-3 * time.Hour)

	r.handleRouterAdvertisement(&ndp.RouterAdvertisement{Options: []ndp.Option{pio(raOldPrefix, 0)}})
	if got := r.CurrentPrefix().Network.Addr().String(); got != raOldPrefix {
		t.Errorf("selected %s, want %s", got, raOldPrefix)
	}
}
