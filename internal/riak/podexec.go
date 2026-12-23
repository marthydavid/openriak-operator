package riak

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// podExecFunc runs a command in a container and returns its trimmed stdout, also when the
// command fails.
type podExecFunc func(ctx context.Context, namespace, pod, container string, command []string) (string, error)

// podExec runs commands through the Kubernetes exec API, the way `kubectl exec` does but without
// needing the kubectl binary (and its version skew and vulnerabilities) in the operator image.
// WebSockets come first. They are opened with a GET, so the operator needs `get` as well as
// `create` on pods/exec. SPDY, deprecated in Kubernetes, is only the fallback for API servers and
// proxies that refuse the upgrade; it is logged because it costs a refused request per command.
func podExec(log logr.Logger, cfg *rest.Config) podExecFunc {
	return func(ctx context.Context, namespace, pod, container string, command []string) (string, error) {
		if cfg == nil {
			return "", fmt.Errorf("cannot exec in pod %s/%s: no Kubernetes client configuration", namespace, pod)
		}
		coreCfg := rest.CopyConfig(cfg)
		coreCfg.APIPath = "/api"
		coreCfg.GroupVersion = &corev1.SchemeGroupVersion
		coreCfg.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
		core, err := rest.RESTClientFor(coreCfg)
		if err != nil {
			return "", fmt.Errorf("build exec client: %w", err)
		}
		url := core.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: container, Command: command, Stdout: true, Stderr: true,
			}, scheme.ParameterCodec).URL()

		ws, err := remotecommand.NewWebSocketExecutor(coreCfg, http.MethodGet, url.String())
		if err != nil {
			return "", fmt.Errorf("build exec client: %w", err)
		}
		spdy, err := remotecommand.NewSPDYExecutor(coreCfg, http.MethodPost, url)
		if err != nil {
			return "", fmt.Errorf("build exec client: %w", err)
		}
		executor, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
			if !httpstream.IsUpgradeFailure(err) && !httpstream.IsHTTPSProxyError(err) {
				return false
			}
			log.Info("exec over WebSocket refused, falling back to SPDY",
				"namespace", namespace, "pod", pod, "reason", err.Error())
			return true
		})
		if err != nil {
			return "", fmt.Errorf("build exec client: %w", err)
		}

		var stdout, stderr bytes.Buffer
		err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
		if err != nil {
			// Keep stdout: riak-admin before 3.2 exits non-zero on a failed command
			// and prints the node's reply (e.g. "This name is already in use") there.
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(stdout.String()), err
	}
}
