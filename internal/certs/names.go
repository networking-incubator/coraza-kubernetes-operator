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
	"sort"
	"strings"
)

// loopbackIPs are covered so a local probe or a sidecar dialling the listener
// over the loopback address does not see a name mismatch.
var loopbackIPs = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}

// ServingNames returns the subject alternative names the xDS serving
// certificate must carry: every form of the operator Service name a Gateway
// could resolve, the advertise address the EnvoyFilter actually dials, and
// whatever extra names the operator was configured with.
//
// advertiseHost is the host part of the advertise address, without its port.
// An IP literal there becomes an IP SAN, not a DNS SAN, because that is the
// only form a verifier will match.
func ServingNames(serviceName, namespace, advertiseHost string, extra []string) (dnsNames []string, ips []net.IP) {
	names := map[string]struct{}{"localhost": {}}
	addrs := map[string]net.IP{}
	for _, ip := range loopbackIPs {
		addrs[ip.String()] = ip
	}

	add := func(value string) {
		value = strings.TrimSpace(value)
		value = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
		// Drop the root label before testing for an address. "10.0.0.7." is an
		// address written as a fully qualified name, and net.ParseIP rejects
		// it; recording it as a DNS SAN would leave the certificate
		// permanently unverifiable, because a verifier matches anything that
		// parses as an address against IP SANs only. The provisioner would
		// then renew on every pass and never succeed.
		value = strings.TrimSuffix(value, ".")
		if value == "" {
			return
		}
		if ip := net.ParseIP(value); ip != nil {
			addrs[ip.String()] = ip
			return
		}
		names[value] = struct{}{}
	}

	if serviceName != "" && namespace != "" {
		add(serviceName)
		add(serviceName + "." + namespace)
		add(serviceName + "." + namespace + ".svc")
		add(serviceName + "." + namespace + ".svc.cluster.local")
	}
	add(advertiseHost)
	for _, name := range extra {
		add(name)
	}

	dnsNames = make([]string, 0, len(names))
	for name := range names {
		dnsNames = append(dnsNames, name)
	}
	ipTexts := make([]string, 0, len(addrs))
	for text := range addrs {
		ipTexts = append(ipTexts, text)
	}
	// Sorted so the SAN list is stable across restarts: an unstable list would
	// make every replica think the stored certificate no longer matches and
	// rewrite it in a loop.
	sort.Strings(dnsNames)
	sort.Strings(ipTexts)
	ips = make([]net.IP, 0, len(ipTexts))
	for _, text := range ipTexts {
		ips = append(ips, addrs[text])
	}
	return dnsNames, ips
}
