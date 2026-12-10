// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kstatus "sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// This spec exercises the CRD-level status defaulting that keeps generic
// kstatus waiters (Flux health checks, Helm v4 statuswait, anything calling
// cli-utils status.Compute) from declaring a just-applied WorkerDeployment
// ready before the first reconcile. Verdicts are computed on unstructured
// objects read straight from the API server — the waiter's view — and the
// mid-rollout and rolled-out phases reuse the real syncConditions code to
// write the conditions the controller writes.
var _ = Describe("WorkerDeployment kstatus defaulting", func() {
	ctx := context.Background()

	// fetchUnstructured reads the object back as untyped JSON, the waiter's view.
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

		By("before the first reconcile")
		fresh := fetchUnstructured(key)
		Expect(fresh.GetGeneration()).To(Equal(int64(1)))
		observed, found, err := unstructured.NestedInt64(fresh.Object, "status", "observedGeneration")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "status.observedGeneration must be defaulted at admission")
		Expect(observed).To(Equal(int64(0)))
		st, msg := kstatusVerdict(fresh)
		Expect(st).To(Equal(kstatus.InProgressStatus), "kstatus said: %s", msg)

		By("mid-rollout: workers not registered yet")
		writeStatus(key, temporaliov1alpha1.VersionStatusNotRegistered)
		st, msg = kstatusVerdict(fetchUnstructured(key))
		Expect(st).To(Equal(kstatus.InProgressStatus), "kstatus said: %s", msg)

		By("rolled out and reconciled")
		writeStatus(key, temporaliov1alpha1.VersionStatusCurrent)
		rolledOut := fetchUnstructured(key)
		st, msg = kstatusVerdict(rolledOut)
		Expect(st).To(Equal(kstatus.CurrentStatus), "kstatus said: %s", msg)

		observed, _, err = unstructured.NestedInt64(rolledOut.Object, "status", "observedGeneration")
		Expect(err).NotTo(HaveOccurred())
		Expect(observed).To(BeNumerically(">", int64(0)))
		buildID, found, err := unstructured.NestedString(rolledOut.Object, "status", "targetVersion", "buildID")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "status.targetVersion must be set once the controller has reconciled")
		Expect(buildID).To(Equal("test-build"))

		By("rejecting a status write with observedGeneration but no targetVersion")
		noTarget := fetchUnstructured(key)
		unstructured.RemoveNestedField(noTarget.Object, "status", "targetVersion")
		err = k8sClient.Status().Update(ctx, noTarget)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the API server to reject a reconciled status without targetVersion")
	})
})
