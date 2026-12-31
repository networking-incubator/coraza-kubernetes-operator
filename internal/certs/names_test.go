/*
Copyright Coraza Kubernetes Operator contributors.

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

package certs

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func ipTexts(ips []net.IP) []string {
	texts := make([]string, 0, len(ips))
	for _, ip := range ips {
		texts = append(texts, ip.String())
	}
	return texts
}

func TestServingNames(t *testing.T) {
	tests := []struct {
		name          string
		serviceName   string
		namespace     string
		advertiseHost string
		extra         []string
		wantNames     []string
		wantIPs       []string
	}{
		{
			name:          "every service form plus the advertise address",
			serviceName:   "coraza",
			namespace:     "coraza-system",
			advertiseHost: "coraza.coraza-system.svc.cluster.local",
			wantNames: []string{
				"coraza", "coraza.coraza-system", "coraza.coraza-system.svc",
				"coraza.coraza-system.svc.cluster.local", "localhost",
			},
			wantIPs: []string{"127.0.0.1", "::1"},
		},
		{
			name:          "an advertise address outside the cluster domain is added",
			serviceName:   "coraza",
			namespace:     "coraza-system",
			advertiseHost: "waf.example.com",
			extra:         []string{"alias.example.com", "  spaced.example.com  "},
			wantNames: []string{
				"alias.example.com", "coraza", "coraza.coraza-system", "coraza.coraza-system.svc",
				"coraza.coraza-system.svc.cluster.local", "localhost", "spaced.example.com",
				"waf.example.com",
			},
			wantIPs: []string{"127.0.0.1", "::1"},
		},
		{
			// A verifier matches an IP against an IP SAN only, never a DNS SAN.
			name:          "an IP advertise address becomes an IP SAN",
			serviceName:   "coraza",
			namespace:     "coraza-system",
			advertiseHost: "10.0.0.7",
			wantNames: []string{
				"coraza", "coraza.coraza-system", "coraza.coraza-system.svc",
				"coraza.coraza-system.svc.cluster.local", "localhost",
			},
			wantIPs: []string{"10.0.0.7", "127.0.0.1", "::1"},
		},
		{
			name:          "a bracketed IPv6 advertise address is unwrapped",
			serviceName:   "",
			namespace:     "",
			advertiseHost: "[2001:db8::1]",
			wantNames:     []string{"localhost"},
			wantIPs:       []string{"127.0.0.1", "2001:db8::1", "::1"},
		},
		{
			// The root label has to come off before the brackets, or the
			// closing bracket survives and the address lands as the DNS name
			// "2001:db8::1]" with no IP SAN to match it.
			name:          "a bracketed IPv6 address keeps its brackets off with a root label",
			serviceName:   "",
			namespace:     "",
			advertiseHost: "[2001:db8::1].",
			wantNames:     []string{"localhost"},
			wantIPs:       []string{"127.0.0.1", "2001:db8::1", "::1"},
		},
		{
			// The asset cluster's SAN matcher is an anchored exact match on
			// the advertise address as written, so both spellings are needed.
			name:          "a name with a root label is covered both ways",
			serviceName:   "coraza",
			namespace:     "ns",
			advertiseHost: "coraza.ns.svc.cluster.local.",
			wantNames: []string{
				"coraza", "coraza.ns", "coraza.ns.svc", "coraza.ns.svc.cluster.local",
				"coraza.ns.svc.cluster.local.", "localhost",
			},
			wantIPs: []string{"127.0.0.1", "::1"},
		},
		{
			// net.ParseIP rejects the trailing dot, so the root label has to
			// come off first. Recorded as a DNS SAN this name could never be
			// verified: a verifier matches anything that parses as an address
			// against IP SANs only, and the provisioner would renew forever.
			name:          "a fully qualified address becomes an IP SAN",
			advertiseHost: "10.0.0.7.",
			wantNames:     []string{"localhost"},
			wantIPs:       []string{"10.0.0.7", "127.0.0.1", "::1"},
		},
		{
			name:          "empty inputs still yield a usable certificate",
			advertiseHost: "",
			wantNames:     []string{"localhost"},
			wantIPs:       []string{"127.0.0.1", "::1"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			names, ips := ServingNames(test.serviceName, test.namespace, test.advertiseHost, test.extra)
			require.Equal(t, test.wantNames, names)
			require.Equal(t, test.wantIPs, ipTexts(ips))
		})
	}
}

// An unstable order would make each replica see the stored certificate as
// wrong and rewrite the Secret on every pass.
func TestServingNamesIsStable(t *testing.T) {
	first, firstIPs := ServingNames("coraza", "ns", "waf.example.com", []string{"b.example.com", "a.example.com"})
	for range 10 {
		names, ips := ServingNames("coraza", "ns", "waf.example.com", []string{"a.example.com", "b.example.com"})
		require.Equal(t, first, names)
		require.Equal(t, ipTexts(firstIPs), ipTexts(ips))
	}
}
