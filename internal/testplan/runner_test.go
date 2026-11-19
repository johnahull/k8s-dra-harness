package testplan

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/johnahull/k8s-dra-harness/internal/runconfig"
	"github.com/johnahull/k8s-dra-harness/pkg/clients"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestConsumerPodUsesOnePodClaimForMultipleRequests(t *testing.T) {
	runner := &Runner{config: &runconfig.TestPlan{WorkloadImage: "example/test"}, namespace: "workload"}
	name := "claim"
	pod := runner.consumerPod("pod", []corev1.PodResourceClaim{{Name: "devices", ResourceClaimName: &name}})
	if len(pod.Spec.ResourceClaims) != 1 || pod.Spec.ResourceClaims[0].Name != "devices" {
		t.Fatalf("pod resource claims = %+v", pod.Spec.ResourceClaims)
	}
	if len(pod.Spec.Containers[0].Resources.Claims) != 1 || pod.Spec.Containers[0].Resources.Claims[0].Name != "devices" {
		t.Fatalf("container resource claims = %+v", pod.Spec.Containers[0].Resources.Claims)
	}
	if pod.Spec.Containers[0].Image != "example/test" {
		t.Fatalf("image=%q", pod.Spec.Containers[0].Image)
	}
}

func TestPCIExpression(t *testing.T) {
	got := pciExpression("resource.kubernetes.io/pciBusID=0000:01:00.0")
	want := `device.attributes["resource.kubernetes.io"].pciBusID == "0000:01:00.0"`
	if got != want {
		t.Fatalf("pciExpression()=%q, want %q", got, want)
	}
}

func TestTargetNodeKeepsSchedulingAndLimitsRestart(t *testing.T) {
	runner := &Runner{config: &runconfig.TestPlan{TargetNode: "gpu-node"}, namespace: "workload"}
	claim := "claim"
	pod := runner.consumerPod("consumer", []corev1.PodResourceClaim{{Name: "device", ResourceClaimName: &claim}})
	if pod.Spec.NodeName != "" || pod.Spec.NodeSelector["kubernetes.io/hostname"] != "gpu-node" {
		t.Fatalf("pod bypasses scheduling or targets wrong node: %+v", pod.Spec)
	}
	selected := runner.restartCandidates([]corev1.Pod{
		{Spec: corev1.PodSpec{NodeName: "gpu-node"}, ObjectMeta: metav1.ObjectMeta{Name: "plugin", Labels: map[string]string{"app.kubernetes.io/component": "kubeletplugin"}}},
		{Spec: corev1.PodSpec{NodeName: "other-node"}, ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{"app.kubernetes.io/component": "kubeletplugin"}}},
		{Spec: corev1.PodSpec{NodeName: "gpu-node"}, ObjectMeta: metav1.ObjectMeta{Name: "controller", Labels: map[string]string{"app.kubernetes.io/component": "controller"}}},
	})
	if len(selected) != 1 || selected[0].Name != "plugin" {
		t.Fatalf("restart selected wrong pods: %+v", selected)
	}
}

func TestCleanupRetainsClaimWhenPodDeletionCannotBeConfirmed(t *testing.T) {
	var claimDeleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/pods/"):
			w.Header().Set("Content-Type", "application/json")
			if _, err := fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`); err != nil {
				t.Errorf("writing test response: %v", err)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
			http.Error(w, "pod list unavailable", http.StatusForbidden)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/resourceclaims/"):
			claimDeleted.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{clients: &clients.Settings{K8s: client}, namespace: "workload", owner: "safe", pods: []string{"pod"}, claims: []string{"claim"}}
	if err := runner.Cleanup(context.Background()); err == nil || !strings.Contains(err.Error(), "retaining test claims") {
		t.Fatalf("cleanup error = %v", err)
	}
	if claimDeleted.Load() {
		t.Fatal("cleanup deleted an allocation that may still be reserved")
	}
}
