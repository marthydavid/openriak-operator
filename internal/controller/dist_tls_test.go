/*
Copyright 2026 OpenRiak Contributors.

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

package controller

import (
	"strings"
	"testing"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

func distCluster(extra ...riakv1.TrustedCASource) *riakv1.RiakCluster {
	c := tlsCluster(extra...)
	c.Spec.TLS.Distribution = &riakv1.DistributionTLS{Enabled: true}
	return c
}

func TestDistTLSEnabled(t *testing.T) {
	if distTLSEnabled(tlsCluster()) {
		t.Error("distribution must be off unless requested")
	}
	if !distTLSEnabled(distCluster()) {
		t.Error("distribution must be on when requested")
	}
	off := distCluster()
	off.Spec.TLS.Enabled = false
	if distTLSEnabled(off) {
		t.Error("distribution requires spec.tls.enabled")
	}
	if distTLSEnabled(&riakv1.RiakCluster{}) {
		t.Error("no TLS block means no distribution TLS")
	}
}

func TestDistTLSConfRequiresMutualVerification(t *testing.T) {
	conf := distTLSConf()
	for _, want := range []string{
		"{server,", "{client,",
		`{cacertfile, "` + distTLSCAFile + `"}`,
		`{certfile, "` + riakTLSCertFile + `"}`,
		`{keyfile, "` + riakTLSKeyFile + `"}`,
		"{verify, verify_peer}",
		"{fail_if_no_peer_cert, true}",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("ssl_dist.conf is missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, riakTLSCACertFile) {
		t.Error("the distribution must trust dist-ca.crt, not the client trust bundle ca.crt")
	}
	if !strings.HasSuffix(strings.TrimSpace(conf), "].") {
		t.Errorf("an ssl_dist_optfile is an Erlang term ending in a period:\n%s", conf)
	}
	if got := strings.Count(conf, "{verify, verify_peer}"); got != 2 {
		t.Errorf("both server and client must verify the peer, got %d", got)
	}
}

func TestTLSVolumeForDistribution(t *testing.T) {
	// Without the bundle: ca.crt comes from the cluster Secret, dist-ca.crt too.
	v := tlsVolume(distCluster())
	if v.Projected == nil || len(v.Projected.Sources) != 2 {
		t.Fatalf("want the cluster Secret plus the ssl_dist ConfigMap: %+v", v)
	}
	paths := map[string]string{}
	for _, it := range v.Projected.Sources[0].Secret.Items {
		paths[it.Path] = it.Key
	}
	for _, p := range []string{"tls.crt", "tls.key", "ca.crt", distTLSCAFileName} {
		if _, ok := paths[p]; !ok {
			t.Errorf("projected Secret is missing %s: %v", p, paths)
		}
	}
	cm := v.Projected.Sources[1].ConfigMap
	if cm == nil || cm.Name != "c-dist-tls" || cm.Items[0].Path != distTLSConfKey {
		t.Fatalf("ssl_dist options must come from the operator ConfigMap: %+v", cm)
	}

	// With additional client CAs: ca.crt is the bundle, dist-ca.crt stays the cluster CA.
	v = tlsVolume(distCluster(secretKey("ext", "ca.crt")))
	if len(v.Projected.Sources) != 3 {
		t.Fatalf("want cluster Secret, trust bundle and ConfigMap: %+v", v)
	}
	for _, it := range v.Projected.Sources[0].Secret.Items {
		if it.Path == "ca.crt" {
			t.Error("with additional CAs, ca.crt must come from the trust bundle only")
		}
	}
	trust := v.Projected.Sources[1].Secret
	if trust.Name != "c-tls-trust" || trust.Items[0].Path != "ca.crt" {
		t.Fatalf("ca.crt must come from the trust bundle: %+v", trust)
	}
	var distCA bool
	for _, it := range v.Projected.Sources[0].Secret.Items {
		distCA = distCA || (it.Path == distTLSCAFileName && it.Key == "ca.crt")
	}
	if !distCA {
		t.Error("dist-ca.crt must be the cluster Secret's own ca.crt")
	}
}

func TestDistTLSErlFlags(t *testing.T) {
	for _, want := range []string{"-proto_dist inet_tls", "-ssl_dist_optfile " + distTLSConfFile, "-riak_core enable_dist_mon false"} {
		if !strings.Contains(distTLSErlFlags, want) {
			t.Errorf("ERL_AFLAGS %q is missing %q", distTLSErlFlags, want)
		}
	}
}

func TestClusterDNSNamesPerPodOnlyWithDistribution(t *testing.T) {
	plain := tlsCluster()
	plain.Spec.Size = 3
	for _, n := range clusterDNSNames(plain) {
		if strings.HasPrefix(n, "c-0.") {
			t.Fatalf("without distribution TLS no per-pod SAN is added, got %v", clusterDNSNames(plain))
		}
	}
	c := distCluster()
	c.Spec.Size = 3
	names := clusterDNSNames(c)
	for _, want := range []string{
		"*.c-headless.ns.svc.cluster.local",
		"c-headless.ns.svc.cluster.local",
		"c-0.c-headless.ns.svc.cluster.local",
		"c-1.c-headless.ns.svc.cluster.local",
		"c-2.c-headless.ns.svc.cluster.local",
	} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("SANs %v are missing %q", names, want)
		}
	}
	for _, n := range names {
		if n == "c-3.c-headless.ns.svc.cluster.local" {
			t.Errorf("only spec.size pods are listed: %v", names)
		}
	}
	cert := buildClusterCertificate(c)
	got := unstructuredNestedStringSlice(unstructuredNestedMap(cert.Object, "spec"), "dnsNames")
	if len(got) != len(names) {
		t.Errorf("the Certificate carries every SAN: %v vs %v", got, names)
	}
}
