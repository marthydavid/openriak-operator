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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/marthydavid/openriak-operator/test/utils"
)

var (
	// Optional Environment Variables:
	// - PROMETHEUS_INSTALL_SKIP=true: Skips Prometheus Operator installation during test setup.
	// - CERT_MANAGER_INSTALL_SKIP=true: Skips CertManager installation during test setup.
	// These variables are useful if Prometheus or CertManager is already installed, avoiding
	// re-installation and conflicts.
	skipPrometheusInstall  = os.Getenv("PROMETHEUS_INSTALL_SKIP") == "true"
	skipCertManagerInstall = os.Getenv("CERT_MANAGER_INSTALL_SKIP") == "true"
	// What this run put on the cluster, and therefore all that AfterSuite may remove. Ginkgo runs
	// AfterSuite even when BeforeSuite failed on its first step, so these start out false.
	installedPrometheusOperator = false
	installedCertManager        = false
	deployedOperator            = false

	// projectImage is the operator image under test. In CI the IMG env var is set
	// to the SHA-tagged image that was built and loaded into Kind by the build job.
	// Locally, fall back to a sensible default so developers can run make test-e2e
	// after a manual docker build.
	projectImage = imageFromEnv()

	// logDir is the directory where diagnostic logs are written after each test.
	// Set E2E_LOG_DIR to override; defaults to /tmp/e2e-logs.
	logDir = func() string {
		if d := os.Getenv("E2E_LOG_DIR"); d != "" {
			return d
		}
		return "/tmp/e2e-logs"
	}()
)

func imageFromEnv() string {
	if img := os.Getenv("IMG"); img != "" {
		return img
	}
	return "ghcr.io/marthydavid/openriak-operator:latest"
}

// TestE2E runs the end-to-end (e2e) test suite for the project. These tests execute in an isolated,
// temporary environment to validate project changes with the the purposed to be used in CI jobs.
// The default setup requires Kind, builds/loads the Manager Docker image locally, and installs
// CertManager and Prometheus.
//
// The suite deletes CRDs, and with them every object of their kinds, so it refuses to run against
// anything but a kind cluster. E2E_CONTEXT=<name> allows another context, by its exact name.
func TestE2E(t *testing.T) {
	out, err := exec.Command("kubectl", "config", "current-context").Output()
	current := strings.TrimSpace(string(out))
	if err != nil || current == "" {
		t.Skip("no current kubeconfig context")
	}
	if !strings.HasPrefix(current, "kind-") && os.Getenv("E2E_CONTEXT") != current {
		t.Skipf("the current context %q is not a kind cluster; this suite would delete its CRDs", current)
	}
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting agents-riak-operator-kubernetes-lifecycle integration test suite\n")
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	By("creating log directory")
	Expect(os.MkdirAll(logDir, 0o755)).To(Succeed())

	By("Ensure that Prometheus is enabled")
	_ = utils.UncommentCode("config/default/kustomization.yaml", "#- ../prometheus", "#")

	By("generating files")
	cmd := exec.Command("make", "generate")
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to run make generate")

	By("generating manifests")
	cmd = exec.Command("make", "manifests")
	_, err = utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to run make manifests")

	// When IMG is set the image was already built and loaded into Kind by the CI
	// build job. Skip the local build+load so the suite tests the exact artifact
	// that will be shipped rather than a second rebuild.
	if os.Getenv("IMG") == "" {
		By("building the manager(Operator) image")
		cmd = exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", projectImage))
		_, err = utils.Run(cmd)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to build the manager(Operator) image")

		By("loading the manager(Operator) image on Kind")
		err = utils.LoadImageToKindClusterWithName(projectImage)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to load the manager(Operator) image into Kind")
	}

	// The tests-e2e are intended to run on a temporary cluster that is created and destroyed for testing.
	// To prevent errors when tests run in environments with Prometheus or CertManager already installed,
	// we check for their presence before execution.
	// Setup Prometheus and CertManager before the suite if not skipped and if not already installed
	if !skipPrometheusInstall {
		By("checking if prometheus is installed already")
		if !utils.IsPrometheusCRDsInstalled() {
			_, _ = fmt.Fprintf(GinkgoWriter, "Installing Prometheus Operator...\n")
			installedPrometheusOperator = true
			Expect(utils.InstallPrometheusOperator()).To(Succeed(), "Failed to install Prometheus Operator")
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: Prometheus Operator is already installed. Skipping installation...\n")
		}
	}
	if !skipCertManagerInstall {
		By("checking if cert manager is installed already")
		if !utils.IsCertManagerCRDsInstalled() {
			_, _ = fmt.Fprintf(GinkgoWriter, "Installing CertManager...\n")
			installedCertManager = true
			Expect(utils.InstallCertManager()).To(Succeed(), "Failed to install CertManager")
		} else {
			_, _ = fmt.Fprintf(GinkgoWriter, "WARNING: CertManager is already installed. Skipping installation...\n")
		}
	}

	// Install CRDs and deploy the controller once for the whole suite. These must
	// live at suite scope (not in a Describe's BeforeAll/AfterAll): Ginkgo randomizes
	// top-level container order, so a per-Describe teardown would remove the CRDs and
	// operator before other Describes (mTLS, cert-auth) run.
	By("creating the manager namespace")
	deployedOperator = true
	_, _ = utils.Run(exec.Command("kubectl", "create", "ns", namespace))

	By("installing CRDs")
	_, err = utils.Run(exec.Command("make", "install"))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to install CRDs")

	By("deploying the controller-manager")
	_, err = utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectImage)))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")
})

var _ = AfterSuite(func() {
	if deployedOperator {
		By("cleaning up the curl-metrics pod")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace, "--ignore-not-found"))

		By("undeploying the controller-manager")
		_, _ = utils.Run(exec.Command("make", "undeploy"))

		By("uninstalling CRDs")
		_, _ = utils.Run(exec.Command("make", "uninstall"))

		By("removing the manager namespace")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", namespace))
	}

	if installedPrometheusOperator {
		_, _ = fmt.Fprintf(GinkgoWriter, "Uninstalling Prometheus Operator...\n")
		utils.UninstallPrometheusOperator()
	}
	if installedCertManager {
		_, _ = fmt.Fprintf(GinkgoWriter, "Uninstalling CertManager...\n")
		utils.UninstallCertManager()
	}
})
