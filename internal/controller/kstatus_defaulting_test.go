// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kstatus "sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// This spec exercises the CRD-level status defaulting that keeps generic kstatus
// waiters (Flux health checks, Helm v4 statuswait, anything calling cli-utils
// status.Compute) from declaring a just-applied WorkerDeployment ready before
// the controller has created a single pod.
//
// status.Compute reads a resource with no status.observedGeneration and no
// conditions as Current. Before the defaults, a freshly created
// WorkerDeployment matched that shape exactly, because the controller only
// writes status during reconcile. The CRD now defaults status to {} and
// observedGeneration to 0 at admission, which leaves the object behind its
// metadata.generation (1) until the first reconcile catches up — kstatus then
// reads InProgress.
//
// The verdicts are computed on unstructured objects read straight from the API
// server, exactly like a waiter does: kstatus is generic and has never heard of
// our types, and the typed client's omitempty would drop a zero
// observedGeneration before kstatus could see it. The mid-rollout and rolled-out
// phases reuse the real syncConditions code to write the conditions the
// controller writes, so the full create → rollout → current sequence is
// exercised end to end through the real API server.
var _ = Describe("WorkerDeployment kstatus defaulting", func() {
	ctx := context.Background()

	// fetchUnstructured reads the object back as untyped JSON off the wire,
	// the same view a kstatus waiter has.
	fetchUnstructured := func(key types.NamespacedName) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(temporaliov1alpha1.GroupVersion.WithKind("WorkerDeployment"))
		ExpectWithOffset(1, k8sClient.Get(ctx, key, u)).To(Succeed())
		return u
	}

	kstatusVerdict := func(u *unstructured.Unstructured) (kstatus.Status, string) {
		res, err := kstatus.Compute(u)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, res).NotTo(BeNil())
		return res.Status, res.Message
	}

	// writeStatus writes the status the controller would have written at this
	// point in the rollout, through the real status subresource.
	writeStatus := func(key types.NamespacedName, targetStatus temporaliov1alpha1.VersionStatus) {
		var wd temporaliov1alpha1.WorkerDeployment
		ExpectWithOffset(1, k8sClient.Get(ctx, key, &wd)).To(Succeed())
		r, _ := newTestReconciler(nil)
		wd.Status.ObservedGeneration = wd.Generation
		wd.Status.TargetVersion.BuildID = "test-build"
		wd.Status.TargetVersion.Status = targetStatus
		r.syncConditions(&wd, nil)
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, &wd)).To(Succeed())
	}

	It("reports InProgress before the first reconcile, InProgress during rollout, and Current once rolled out", func() {
		wd := makeWD("kstatus-defaulting", "default", "conn")
		wd.ResourceVersion = ""
		Expect(k8sClient.Create(ctx, wd)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, wd)
		})

		key := types.NamespacedName{Name: wd.Name, Namespace: wd.Namespace}

		By("before the first reconcile: CRD defaults leave the object behind its generation")
		fresh := fetchUnstructured(key)
		Expect(fresh.GetGeneration()).To(Equal(int64(1)))
		// The default the whole fix hinges on, observed through the real API
		// server rather than set by the client: without it the field is absent
		// and kstatus reads the object as Current.
		observed, found, err := unstructured.NestedInt64(fresh.Object, "status", "observedGeneration")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "status.observedGeneration must be defaulted at admission")
		Expect(observed).To(Equal(int64(0)))
		st, msg := kstatusVerdict(fresh)
		Expect(st).To(Equal(kstatus.InProgressStatus), "kstatus said: %s", msg)

		By("while the child Deployment rolls out: workers not registered yet")
		writeStatus(key, temporaliov1alpha1.VersionStatusNotRegistered)
		st, msg = kstatusVerdict(fetchUnstructured(key))
		Expect(st).To(Equal(kstatus.InProgressStatus), "kstatus said: %s", msg)

		By("after the child Deployment is rolled out and reconciled")
		writeStatus(key, temporaliov1alpha1.VersionStatusCurrent)
		rolledOut := fetchUnstructured(key)
		st, msg = kstatusVerdict(rolledOut)
		Expect(st).To(Equal(kstatus.CurrentStatus), "kstatus said: %s", msg)

		// targetVersion is optional only so a fresh CR's empty status validates
		// against the schema; once the controller has reconciled it must be set.
		observed, _, err = unstructured.NestedInt64(rolledOut.Object, "status", "observedGeneration")
		Expect(err).NotTo(HaveOccurred())
		Expect(observed).To(BeNumerically(">", int64(0)))
		buildID, found, err := unstructured.NestedString(rolledOut.Object, "status", "targetVersion", "buildID")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "status.targetVersion must be set once the controller has reconciled")
		Expect(buildID).To(Equal("test-build"))
	})
})
