/*
Copyright 2026.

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

package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

// distTLSEvalScript runs an Erlang expression on the node through riak eval, the
// way riakAdminScript does for riak-admin: pointed at the generated vm.args. The
// RPC itself travels over the node's distribution, so a reply also proves that a
// riak-admin style tool can still reach the node when the distribution is TLS.
const distTLSEvalScript = `VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args 2>/dev/null | tail -1) ` +
	`exec riak eval "$1"`

// nodeProtoDist asks one Riak node which distribution protocol it runs.
func nodeProtoDist(ctx context.Context, ns, pod string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", "exec", "-n", ns, pod, "-c", "riak", "--",
		"sh", "-c", distTLSEvalScript, "riak", "init:get_argument(proto_dist).").CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("kubectl exec %s riak eval: %w", pod, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// connectedPeers asks a node how many other nodes it is connected to.
func connectedPeers(ctx context.Context, ns, pod string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", "exec", "-n", ns, pod, "-c", "riak", "--",
		"sh", "-c", distTLSEvalScript, "riak", "length(nodes()).").CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// verifyDistTLS checks, for every cluster with -dist-tls, that status reports the
// distribution ready and that every node really runs inet_tls and is connected to
// every other node (so the nodes did form a cluster over TLS).
func verifyDistTLS(ctx context.Context, c client.Client, o opts) ([]string, error) {
	if !o.distTLS {
		return nil, nil
	}
	clusters := &riakv1.RiakClusterList{}
	if err := c.List(ctx, clusters, client.InNamespace(o.namespace)); err != nil {
		return nil, err
	}
	var (
		mu       sync.Mutex
		problems []string
		wg       sync.WaitGroup
		sem      = make(chan struct{}, o.verifyWorkers)
	)
	fail := func(format string, a ...interface{}) {
		mu.Lock()
		problems = append(problems, fmt.Sprintf(format, a...))
		mu.Unlock()
	}
	for i := range clusters.Items {
		cl := clusters.Items[i]
		if !cl.Status.TLSStatus.DistributionReady {
			fail("%s: status.tlsStatus.distributionReady is false", cl.Name)
		}
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace(o.namespace),
			client.MatchingLabels{"app": "riak", "cluster": cl.Name}); err != nil {
			return nil, err
		}
		want := int(cl.Spec.Size) - 1
		for _, p := range pods.Items {
			wg.Add(1)
			sem <- struct{}{}
			go func(pod string) {
				defer wg.Done()
				defer func() { <-sem }()
				out, err := nodeProtoDist(ctx, o.namespace, pod)
				if err != nil {
					fail("%s: %v: %s", pod, err, out)
					return
				}
				if !strings.Contains(out, "inet_tls") {
					fail("%s: proto_dist is %q, want inet_tls", pod, out)
					return
				}
				peers, err := connectedPeers(ctx, o.namespace, pod)
				if err != nil || strings.TrimSpace(peers) == "" {
					fail("%s: counting connected nodes: %v %s", pod, err, peers)
					return
				}
				if peers != fmt.Sprint(want) && want >= 0 {
					// riak eval itself is a hidden node, not counted by nodes()
					fail("%s: connected to %s peers over TLS distribution, want %d", pod, peers, want)
				}
			}(p.Name)
		}
	}
	wg.Wait()
	return problems, nil
}

// verifyDistTLSEventually retries verifyDistTLS: pods roll and certificates are
// issued asynchronously.
func verifyDistTLSEventually(ctx context.Context, c client.Client, o opts) error {
	if !o.distTLS {
		return nil
	}
	fmt.Println("\n── verifying Erlang distribution over mutual TLS ──")
	deadline := time.Now().Add(o.verifyTimeout)
	for {
		problems, err := verifyDistTLS(ctx, c, o)
		if err != nil {
			return err
		}
		if len(problems) == 0 {
			fmt.Println("DIST-TLS OK: every node runs inet_tls and is connected to every other node")
			return nil
		}
		if time.Now().After(deadline) {
			for _, p := range problems {
				fmt.Println("  DIST-TLS:", p)
			}
			return fmt.Errorf("%d distribution TLS problems", len(problems))
		}
		fmt.Printf("  %d distribution TLS problems, retrying...\n", len(problems))
		time.Sleep(10 * time.Second)
	}
}
