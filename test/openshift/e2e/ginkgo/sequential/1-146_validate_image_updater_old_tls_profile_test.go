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

package sequential

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	argov1beta1api "github.com/redhat-developer/gitops-operator/argocd-operator/api/v1beta1"
	"github.com/redhat-developer/gitops-operator/test/openshift/e2e/ginkgo/fixture"
	argocdFixture "github.com/redhat-developer/gitops-operator/test/openshift/e2e/ginkgo/fixture/argocd"
	k8sFixture "github.com/redhat-developer/gitops-operator/test/openshift/e2e/ginkgo/fixture/k8s"
	fixtureUtils "github.com/redhat-developer/gitops-operator/test/openshift/e2e/ginkgo/fixture/utils"
)

// GITOPS-11592 (1.22.0, fixed in 1.22.2): the operator passes the cluster-wide APIServer
// TLS profile to the Image Updater as --tlsminversion/--tlsciphers. With OpenShift's Old
// profile (minimum TLS 1.0, plus TLS 1.2-only GCM and ChaCha20 suites) Image Updater's
// ValidateTLSConfig rejected the combination ("cipher suite ... is not supported by
// minimum TLS version 1.0"), and the webhook container exited instead of serving.
// Upstream fix: argoproj-labs/argocd-image-updater#1851.
//
// The only way to give the operator that profile is the cluster-wide APIServer setting, so
// this test changes it and puts it back. That rolls out kube-apiserver twice, so the test
// waits for kube-apiserver to settle before it returns. It is skipped on hosted control
// planes, where the HostedCluster owns the APIServer configuration and reverts changes.
var _ = Describe("GitOps Operator Sequential E2E Tests", func() {

	Context("1-146_validate_image_updater_old_tls_profile", func() {

		var (
			ctx         context.Context
			k8sClient   client.Client
			ns          *corev1.Namespace
			cleanupFunc func()
		)

		BeforeEach(func() {
			fixture.EnsureSequentialCleanSlate()
			k8sClient, _ = fixtureUtils.GetE2ETestKubeClient()
			ctx = context.Background()
		})

		AfterEach(func() {
			fixture.OutputDebugOnFail(ns)
			if cleanupFunc != nil {
				cleanupFunc()
			}
		})

		It("starts the Image Updater webhook when the cluster uses the Old TLS profile", Label("openshift"), func() {

			fixture.EnsureRunningOnOpenShift()

			infra := &configv1.Infrastructure{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(infra), infra)).To(Succeed())
			if infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
				Skip("the APIServer TLS profile of a hosted control plane is owned by its HostedCluster")
			}

			apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(apiServer), apiServer)).To(Succeed())
			originalProfile := apiServer.Spec.TLSSecurityProfile.DeepCopy()
			if originalProfile != nil && originalProfile.Type == configv1.TLSProfileOldType {
				Skip("the cluster already uses the Old TLS profile; this test needs to change it")
			}

			ns, cleanupFunc = fixture.CreateRandomE2ETestNamespaceWithCleanupFunc()

			By("creating Argo CD with the Image Updater webhook exposed through a Route")
			quaySecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "quay-webhook", Namespace: ns.Name},
				StringData: map[string]string{"secret": "my-quay-secret"},
			}
			Expect(k8sClient.Create(ctx, quaySecret)).To(Succeed())

			argoCD := &argov1beta1api.ArgoCD{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: ns.Name},
				Spec: argov1beta1api.ArgoCDSpec{
					ImageUpdater: argov1beta1api.ArgoCDImageUpdaterSpec{
						Enabled: true,
						WebhookServer: argov1beta1api.ImageUpdaterWebhookServerSpec{
							Route: argov1beta1api.ArgoCDRouteSpec{Enabled: true},
							Secrets: &argov1beta1api.ImageUpdaterWebhookSecretsSpec{
								Quay: &argov1beta1api.WebhookSecretKeySelector{Name: quaySecret.Name, Key: "secret"},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, argoCD)).To(Succeed())
			Eventually(argoCD, "5m", "5s").Should(argocdFixture.BeAvailable())

			depl := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "example-argocd-image-updater-controller", Namespace: ns.Name}}
			route := &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "example-image-updater-webhook", Namespace: ns.Name}}
			Eventually(route, "2m", "5s").Should(k8sFixture.ExistByName())

			By("checking the webhook answers under the cluster's current TLS profile")
			expectWebhookAnswers(route, "my-quay-secret")
			argsBefore := imageUpdaterArgs(k8sClient, depl)
			GinkgoWriter.Println("Image Updater args before:", strings.Join(argsBefore, " "))

			By("switching the cluster to the Old TLS profile")
			setAPIServerTLSProfile(&configv1.TLSSecurityProfile{Type: configv1.TLSProfileOldType, Old: &configv1.OldTLSProfile{}})
			// DeferCleanup runs after AfterEach has deleted the test namespace, so it waits on
			// the operator and kube-apiserver rather than on this test's Argo CD.
			DeferCleanup(func() {
				By("restoring the cluster's TLS profile")
				restoredAt := time.Now()
				setAPIServerTLSProfile(originalProfile)
				By("waiting for the operator to restart with the restored profile")
				waitForOperatorRestartedAfter(k8sClient, restoredAt)
				By("waiting for kube-apiserver to finish rolling out, so later tests see a settled cluster")
				waitForClusterOperatorSettled(k8sClient, "kube-apiserver")
			})

			By("waiting for the operator to restart and pass the Old profile to the Image Updater")
			// The operator watches the profile and restarts itself when it changes; the new
			// arguments are the sign that it has reconciled with the new profile.
			var argsOld []string
			Eventually(func() bool {
				argsOld = imageUpdaterArgs(k8sClient, depl)
				return len(argsOld) > 0 && !slices.Equal(argsOld, argsBefore)
			}, "10m", "10s").Should(BeTrue(), "the Image Updater arguments did not change after switching to the Old profile")
			GinkgoWriter.Println("Image Updater args with the Old profile:", strings.Join(argsOld, " "))

			By("verifying the Image Updater rolls out with those arguments and stays up")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(depl), depl)).To(Succeed())
				g.Expect(depl.Status.ObservedGeneration).To(Equal(depl.Generation))
				g.Expect(depl.Status.UpdatedReplicas).To(Equal(int32(1)))
				g.Expect(depl.Status.ReadyReplicas).To(Equal(int32(1)))
				g.Expect(depl.Status.Replicas).To(Equal(int32(1)))
			}, "5m", "5s").Should(Succeed())
			// A container that exits on startup can still be Ready for a moment between
			// restarts, so also check that it is not restarting.
			Consistently(func() int32 {
				return imageUpdaterRestarts(k8sClient, depl)
			}, "60s", "10s").Should(BeZero(), "the Image Updater container is restarting under the Old profile")

			By("verifying the webhook answers under the Old profile")
			expectWebhookAnswers(route, "my-quay-secret")
		})
	})
})

func setAPIServerTLSProfile(profile *configv1.TLSSecurityProfile) {
	apiServer := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	k8sFixture.Update(apiServer, func(o client.Object) {
		o.(*configv1.APIServer).Spec.TLSSecurityProfile = profile.DeepCopy()
	})
}

func imageUpdaterArgs(k8sClient client.Client, depl *appsv1.Deployment) []string {
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(depl), depl); err != nil {
		GinkgoWriter.Println(err)
		return nil
	}
	for _, c := range depl.Spec.Template.Spec.Containers {
		if c.Name == "argocd-image-updater-controller" {
			return slices.Clone(c.Args)
		}
	}
	return nil
}

// waitForOperatorRestartedAfter waits until the operator Deployment has a ready pod that
// started after since: the operator exits when the cluster TLS profile changes, and the
// Deployment starts a new one.
func waitForOperatorRestartedAfter(k8sClient client.Client, since time.Time) {
	depl := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "openshift-gitops-operator-controller-manager", Namespace: "openshift-gitops-operator"}}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(depl), depl)).To(Succeed())
		pods := &corev1.PodList{}
		g.Expect(k8sClient.List(context.Background(), pods, client.InNamespace(depl.Namespace),
			client.MatchingLabels(depl.Spec.Selector.MatchLabels))).To(Succeed())
		restarted := false
		for _, pod := range pods.Items {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Ready && cs.State.Running != nil && cs.State.Running.StartedAt.After(since) {
					restarted = true
				}
			}
		}
		g.Expect(restarted).To(BeTrue(), "no operator container started after %s is ready yet", since.Format(time.RFC3339))
	}, "10m", "10s").Should(Succeed())
}

func imageUpdaterRestarts(k8sClient client.Client, depl *appsv1.Deployment) int32 {
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(depl), depl); err != nil {
		GinkgoWriter.Println(err)
		return 0
	}
	pods := &corev1.PodList{}
	if err := k8sClient.List(context.Background(), pods, client.InNamespace(depl.Namespace),
		client.MatchingLabels(depl.Spec.Selector.MatchLabels)); err != nil {
		GinkgoWriter.Println(err)
		return 0
	}
	var restarts int32
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		for _, cs := range pod.Status.ContainerStatuses {
			restarts += cs.RestartCount
		}
	}
	return restarts
}

func waitForClusterOperatorSettled(k8sClient client.Client, name string) {
	co := &configv1.ClusterOperator{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(co), co)).To(Succeed())
		status := map[configv1.ClusterStatusConditionType]configv1.ConditionStatus{}
		for _, c := range co.Status.Conditions {
			status[c.Type] = c.Status
		}
		g.Expect(status[configv1.OperatorAvailable]).To(Equal(configv1.ConditionTrue))
		g.Expect(status[configv1.OperatorProgressing]).To(Equal(configv1.ConditionFalse))
		g.Expect(status[configv1.OperatorDegraded]).To(Equal(configv1.ConditionFalse))
	}, "45m", "30s").Should(Succeed())
}

// expectWebhookAnswers posts a Quay webhook through the Route and waits for Image Updater's
// own "processing" answer, which proves the request reached the running webhook server.
func expectWebhookAnswers(route *routev1.Route, secret string) {
	k8sClient, _ := fixtureUtils.GetE2ETestKubeClient()
	Eventually(func() string {
		_ = k8sClient.Get(context.Background(), client.ObjectKeyFromObject(route), route)
		return route.Spec.Host
	}, "2m", "5s").ShouldNot(BeEmpty())

	const payload = `{"repository":"argoprojlabs/argocd-image-updater","docker_url":"quay.io/argoprojlabs/argocd-image-updater","updated_tags":["e2e"]}`
	webhookURL := "https://" + route.Spec.Host + "/webhook?" + url.Values{"type": {"quay.io"}, "secret": {secret}}.Encode()
	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec G402 // e2e test against an operator-managed route
		},
	}
	Eventually(func(g Gomega) {
		resp, err := httpClient.Post(webhookURL, "application/json", bytes.NewBufferString(payload))
		g.Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		g.Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("image updater webhook response: %d %q\n", resp.StatusCode, string(body))
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
		g.Expect(string(body)).To(ContainSubstring("Webhook received and processing"))
	}, "5m", "5s").Should(Succeed())
}
