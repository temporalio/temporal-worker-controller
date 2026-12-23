package k8s

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// expectedWorkerResourceTemplateName replicates the naming logic for use in tests.
func expectedWorkerResourceTemplateName(twdName, wrtName, buildID string) string {
	h := sha256.Sum256([]byte(twdName + wrtName + buildID))
	hashSuffix := hex.EncodeToString(h[:4])
	raw := CleanStringForDNS(twdName + "-" + wrtName + "-" + buildID)
	prefix := strings.TrimRight(TruncateString(raw, 47-9), "-")
	return prefix + "-" + hashSuffix
}

func TestComputeWorkerResourceTemplateGroupName(t *testing.T) {
	plain := ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-a")
	assert.Equal(t, plain, ComputeWorkerResourceTemplateGroupName("my-worker", "my-hpa", temporaliov1alpha1.DefaultWorkerGroupName, "build-a"),
		"templates of WorkerDeployments without groups keep their copies")
	assert.Equal(t, plain, ComputeWorkerResourceTemplateGroupName("my-worker", "my-hpa", "", "build-a"))

	workflows := ComputeWorkerResourceTemplateGroupName("my-worker", "my-hpa", "workflows", "build-a")
	activities := ComputeWorkerResourceTemplateGroupName("my-worker", "my-hpa", "activities", "build-a")
	assert.True(t, strings.HasPrefix(workflows, "my-worker-my-hpa-workflows-build-a-"), workflows)
	assert.NotEqual(t, workflows, activities)
	assert.NotEqual(t, plain, workflows)

	long := ComputeWorkerResourceTemplateGroupName(strings.Repeat("w", 40), strings.Repeat("r", 40), strings.Repeat("g", 24), "build-a")
	assert.LessOrEqual(t, len(long), 47)
	assert.NotEqual(t, long, ComputeWorkerResourceTemplateGroupName(strings.Repeat("w", 40), strings.Repeat("r", 40), strings.Repeat("g", 24), "build-b"))
}

func TestComputeWorkerResourceTemplateName(t *testing.T) {
	t.Run("short names produce human-readable result with hash suffix", func(t *testing.T) {
		got := ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "image-abc123")
		// Should start with the human-readable prefix
		assert.True(t, strings.HasPrefix(got, "my-worker-my-hpa-image-abc123-"), "got: %q", got)
		// Should be ≤ 47 chars
		assert.LessOrEqual(t, len(got), 47)
	})

	t.Run("special chars are cleaned for DNS", func(t *testing.T) {
		got := ComputeWorkerResourceTemplateName("my_worker", "my/hpa", "image:latest")
		assert.True(t, strings.HasPrefix(got, "my-worker-my-hpa-image-latest-"), "got: %q", got)
		assert.LessOrEqual(t, len(got), 47)
	})

	t.Run("deterministic — same inputs always produce same name", func(t *testing.T) {
		a := ComputeWorkerResourceTemplateName("w", "r", "b1")
		b := ComputeWorkerResourceTemplateName("w", "r", "b1")
		assert.Equal(t, a, b)
	})

	t.Run("different buildIDs always produce different names (hash suffix)", func(t *testing.T) {
		// Even if the prefix would be identical after truncation, the hash must differ.
		name1 := ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-aaa")
		name2 := ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-bbb")
		assert.NotEqual(t, name1, name2)
	})

	t.Run("very long names are still ≤ 47 chars and distinct per buildID", func(t *testing.T) {
		longTWD := strings.Repeat("w", 63)
		longWRT := strings.Repeat("r", 253) // maximum k8s object name
		buildID1 := "build-" + strings.Repeat("a", 57)
		buildID2 := "build-" + strings.Repeat("b", 57)

		n1 := ComputeWorkerResourceTemplateName(longTWD, longWRT, buildID1)
		n2 := ComputeWorkerResourceTemplateName(longTWD, longWRT, buildID2)

		assert.LessOrEqual(t, len(n1), 47, "name1 length: %d", len(n1))
		assert.LessOrEqual(t, len(n2), 47, "name2 length: %d", len(n2))
		assert.NotEqual(t, n1, n2, "names must differ even when prefix is fully truncated")
	})

	t.Run("name matches expected formula", func(t *testing.T) {
		got := ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "abc123")
		assert.Equal(t, expectedWorkerResourceTemplateName("my-worker", "my-hpa", "abc123"), got)
	})
}

func TestComputeSelectorLabels(t *testing.T) {
	labels := ComputeSelectorLabels("my-worker", "abc-123")
	assert.Equal(t, "my-worker", labels[WorkerDeploymentNameLabel])
	assert.Equal(t, "abc-123", labels[BuildIDLabel])
}

func TestAutoInjectFields_ScaleTargetRef(t *testing.T) {
	selectorLabels := map[string]string{
		BuildIDLabel:              "abc123",
		WorkerDeploymentNameLabel: "my-worker",
	}

	t.Run("does not inject scaleTargetRef when key is entirely absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"minReplicas": 1,
			"maxReplicas": 5,
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		_, hasKey := spec["scaleTargetRef"]
		assert.False(t, hasKey, "scaleTargetRef should not be injected when absent (user must opt in with {})")
	})

	t.Run("injects scaleTargetRef when empty object (opt-in sentinel)", func(t *testing.T) {
		spec := map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		ref, ok := spec["scaleTargetRef"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "my-worker-abc123", ref["name"])
		assert.Equal(t, "Deployment", ref["kind"])
		assert.Equal(t, appsv1.SchemeGroupVersion.String(), ref["apiVersion"])
	})

	t.Run("does not overwrite existing scaleTargetRef", func(t *testing.T) {
		spec := map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{
				"name": "custom-deployment",
				"kind": "Deployment",
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		ref := spec["scaleTargetRef"].(map[string]interface{})
		assert.Equal(t, "custom-deployment", ref["name"], "should not overwrite user-provided ref")
	})
}

func TestAutoInjectFields_TargetRef(t *testing.T) {
	selectorLabels := map[string]string{
		BuildIDLabel:              "abc123",
		WorkerDeploymentNameLabel: "my-worker",
	}

	t.Run("does not inject targetRef when key is entirely absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"updatePolicy": map[string]interface{}{"updateMode": "Initial"},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		_, hasKey := spec["targetRef"]
		assert.False(t, hasKey, "targetRef should not be injected when absent (user must opt in with {})")
	})

	t.Run("injects targetRef when empty object (opt-in sentinel)", func(t *testing.T) {
		spec := map[string]interface{}{
			"targetRef": map[string]interface{}{},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		ref, ok := spec["targetRef"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "my-worker-abc123", ref["name"])
		assert.Equal(t, "Deployment", ref["kind"])
		assert.Equal(t, appsv1.SchemeGroupVersion.String(), ref["apiVersion"])
	})

	t.Run("does not overwrite existing targetRef", func(t *testing.T) {
		spec := map[string]interface{}{
			"targetRef": map[string]interface{}{
				"name": "custom-deployment",
				"kind": "Deployment",
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		ref := spec["targetRef"].(map[string]interface{})
		assert.Equal(t, "custom-deployment", ref["name"], "should not overwrite user-provided ref")
	})

	t.Run("does not inject a targetRef nested below spec", func(t *testing.T) {
		spec := map[string]interface{}{
			"policy": map[string]interface{}{
				"targetRef": map[string]interface{}{},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		nested := spec["policy"].(map[string]interface{})
		assert.Empty(t, nested["targetRef"], "targetRef is injected only at spec.targetRef")
	})
}

func TestAutoInjectFields_MatchLabels(t *testing.T) {
	selectorLabels := map[string]string{
		BuildIDLabel:              "abc123",
		WorkerDeploymentNameLabel: "my-worker",
	}

	t.Run("does not inject matchLabels when key is absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"selector": map[string]interface{}{},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		selector := spec["selector"].(map[string]interface{})
		_, hasKey := selector["matchLabels"]
		assert.False(t, hasKey, "matchLabels should not be injected when absent (user must opt in with {})")
	})

	t.Run("injects matchLabels when empty object (opt-in sentinel)", func(t *testing.T) {
		spec := map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		selector := spec["selector"].(map[string]interface{})
		labels, ok := selector["matchLabels"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "abc123", labels[BuildIDLabel])
		assert.Equal(t, "my-worker", labels[WorkerDeploymentNameLabel])
	})

	t.Run("does not overwrite existing matchLabels", func(t *testing.T) {
		spec := map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{
					"custom": "label",
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, nil)
		selector := spec["selector"].(map[string]interface{})
		labels := selector["matchLabels"].(map[string]interface{})
		assert.Equal(t, "label", labels["custom"], "should not overwrite user-provided labels")
	})

	// pod selector labels must NOT bleed into metric selectors (separate injection paths).
	t.Run("pod selector labels are not injected into metric selector matchLabels", func(t *testing.T) {
		metricLabels := map[string]string{
			"temporal_worker_deployment_name": "default_my-worker",
			"temporal_worker_build_id":        "abc123",
			"temporal_namespace":              "my-ns",
		}
		spec := map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{}, // opt-in for pod selector
			},
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name": "temporal_approximate_backlog_count",
							"selector": map[string]interface{}{
								"matchLabels": map[string]interface{}{}, // opt-in for metric selector
							},
						},
					},
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", selectorLabels, metricLabels)

		// spec.selector.matchLabels gets pod selector labels only
		topSelector := spec["selector"].(map[string]interface{})
		topLabels, ok := topSelector["matchLabels"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "abc123", topLabels[BuildIDLabel])
		assert.NotContains(t, topLabels, "temporal_worker_deployment_name", "pod selector must not get metric labels")

		// metric selector gets temporal metric labels only
		metrics := spec["metrics"].([]interface{})
		ml := metrics[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "default_my-worker", ml["temporal_worker_deployment_name"])
		assert.Equal(t, "abc123", ml["temporal_worker_build_id"])
		assert.Equal(t, "my-ns", ml["temporal_namespace"])
		assert.NotContains(t, ml, BuildIDLabel, "metric selector must not get pod selector labels")
	})
}

func TestAutoInjectFields_MetricSelector(t *testing.T) {
	metricLabels := map[string]string{
		"temporal_worker_deployment_name": "default_my-worker",
		"temporal_worker_build_id":        "abc123",
		"temporal_namespace":              "my-ns",
	}
	podLabels := map[string]string{BuildIDLabel: "abc123", WorkerDeploymentNameLabel: "my-worker"}

	metricSpec := func(matchLabels interface{}) map[string]interface{} {
		return map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name": "temporal_approximate_backlog_count",
							"selector": map[string]interface{}{
								"matchLabels": matchLabels,
							},
						},
					},
				},
			},
		}
	}

	t.Run("injects temporal labels when matchLabels is empty ({})", func(t *testing.T) {
		spec := metricSpec(map[string]interface{}{})
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		ml := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "default_my-worker", ml["temporal_worker_deployment_name"])
		assert.Equal(t, "abc123", ml["temporal_worker_build_id"])
		assert.Equal(t, "my-ns", ml["temporal_namespace"])
	})

	t.Run("merges temporal labels alongside user labels", func(t *testing.T) {
		spec := metricSpec(map[string]interface{}{"task_type": "Activity"})
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		ml := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "Activity", ml["task_type"], "user label must be preserved")
		assert.Equal(t, "default_my-worker", ml["temporal_worker_deployment_name"])
		assert.Equal(t, "abc123", ml["temporal_worker_build_id"])
	})

	t.Run("does not inject when matchLabels key is absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name":     "temporal_approximate_backlog_count",
							"selector": map[string]interface{}{},
						},
					},
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		sel := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})
		_, hasMatchLabels := sel["matchLabels"]
		assert.False(t, hasMatchLabels, "matchLabels must not be created when absent")
	})

	t.Run("no-op when metricSelectorLabels is nil", func(t *testing.T) {
		spec := metricSpec(map[string]interface{}{})
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, nil)
		ml := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Empty(t, ml, "no metric labels should be injected when metricSelectorLabels is nil")
	})
}

// wpaMatchLabels extracts spec.metrics[i].external.metricSelector.matchLabels from the
// given rendered spec for WPA-path assertions.
func wpaMatchLabels(t *testing.T, spec map[string]interface{}, i int) map[string]interface{} {
	t.Helper()
	entry := spec["metrics"].([]interface{})[i].(map[string]interface{})
	ext := entry["external"].(map[string]interface{})
	sel := ext["metricSelector"].(map[string]interface{})
	ml, ok := sel["matchLabels"].(map[string]interface{})
	require.True(t, ok, "metricSelector.matchLabels must be a map")
	return ml
}

func TestAutoInjectFields_WPAMetricSelector(t *testing.T) {
	metricLabels := map[string]string{
		"temporal_worker_deployment_name": "default_my-worker",
		"temporal_worker_build_id":        "abc123",
		"temporal_namespace":              "my-ns",
	}
	podLabels := map[string]string{BuildIDLabel: "abc123", WorkerDeploymentNameLabel: "my-worker"}

	// wpaEntry builds a Watermark Pod Autoscaler (datadoghq.com/v1alpha1) shaped metrics
	// entry: external.metricSelector.matchLabels.
	wpaEntry := func(matchLabels interface{}) map[string]interface{} {
		return map[string]interface{}{
			"type": "External",
			"external": map[string]interface{}{
				"metricName":     "temporal_approximate_backlog_count",
				"metricSelector": map[string]interface{}{"matchLabels": matchLabels},
			},
		}
	}
	// hpaEntry builds an autoscaling/v2 shaped metrics entry.
	hpaEntry := func(matchLabels interface{}) map[string]interface{} {
		return map[string]interface{}{
			"type": "External",
			"external": map[string]interface{}{
				"metric": map[string]interface{}{
					"name":     "temporal_approximate_backlog_count",
					"selector": map[string]interface{}{"matchLabels": matchLabels},
				},
			},
		}
	}

	assertInjected := func(t *testing.T, ml map[string]interface{}) {
		t.Helper()
		assert.Equal(t, "default_my-worker", ml["temporal_worker_deployment_name"])
		assert.Equal(t, "abc123", ml["temporal_worker_build_id"])
		assert.Equal(t, "my-ns", ml["temporal_namespace"])
	}

	t.Run("injects temporal labels when metricSelector.matchLabels is empty ({})", func(t *testing.T) {
		spec := map[string]interface{}{"metrics": []interface{}{wpaEntry(map[string]interface{}{})}}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		assertInjected(t, wpaMatchLabels(t, spec, 0))
	})

	t.Run("merges temporal labels alongside user labels", func(t *testing.T) {
		spec := map[string]interface{}{"metrics": []interface{}{wpaEntry(map[string]interface{}{"task_type": "Activity"})}}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		ml := wpaMatchLabels(t, spec, 0)
		assert.Equal(t, "Activity", ml["task_type"], "user label must be preserved")
		assertInjected(t, ml)
	})

	t.Run("does not inject when metricSelector present but matchLabels key absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metricName":     "temporal_approximate_backlog_count",
						"metricSelector": map[string]interface{}{},
					},
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		sel := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metricSelector"].(map[string]interface{})
		_, hasMatchLabels := sel["matchLabels"]
		assert.False(t, hasMatchLabels, "matchLabels must not be created when absent")
	})

	t.Run("does not inject when metricSelector key entirely absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type":     "External",
					"external": map[string]interface{}{"metricName": "some_metric"},
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		ext := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})
		_, hasMetricSelector := ext["metricSelector"]
		assert.False(t, hasMetricSelector, "metricSelector must not be created when absent")
	})

	t.Run("HPA and WPA shapes coexist in the same metrics list", func(t *testing.T) {
		spec := map[string]interface{}{"metrics": []interface{}{hpaEntry(map[string]interface{}{}), wpaEntry(map[string]interface{}{})}}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, metricLabels)
		// HPA entry (index 0) still gets labels on its own path.
		hpaML := spec["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "default_my-worker", hpaML["temporal_worker_deployment_name"])
		// WPA entry (index 1) gets labels on its path.
		assertInjected(t, wpaMatchLabels(t, spec, 1))
	})

	t.Run("no-op when metricSelectorLabels is nil", func(t *testing.T) {
		spec := map[string]interface{}{"metrics": []interface{}{wpaEntry(map[string]interface{}{})}}
		autoInjectFields(spec, "my-worker-abc123", "my-worker", "abc123", "my-temporal-ns", podLabels, nil)
		assert.Empty(t, wpaMatchLabels(t, spec, 0), "no metric labels should be injected when metricSelectorLabels is nil")
	})
}

func TestStripMetricLabelPrefix(t *testing.T) {
	labels := map[string]string{
		"temporal_worker_deployment_name": "default_my-worker",
		"temporal_worker_build_id":        "abc123",
		"temporal_namespace":              "my-ns",
	}

	stripped := stripMetricLabelPrefix(labels, "temporal_")

	assert.Equal(t, map[string]string{
		"worker_deployment_name": "default_my-worker",
		"worker_build_id":        "abc123",
		"namespace":              "my-ns",
	}, stripped)
	assert.Contains(t, labels, "temporal_worker_deployment_name", "input map must not be mutated")
}

// scaledObjectSpec builds a minimal KEDA ScaledObject spec with one temporal trigger
// whose metadata starts with the given base entries.
func scaledObjectSpec(temporalMetadata map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"scaleTargetRef": map[string]interface{}{}, // opt in to auto-injection
		"triggers": []interface{}{
			map[string]interface{}{
				"type":     "temporal",
				"metadata": temporalMetadata,
			},
		},
	}
}

func TestAutoInjectFields_TemporalTriggerMetadata(t *testing.T) {
	const twdName = "my-worker"
	const buildID = "abc123"

	t.Run("injects workerDeploymentName, workerDeploymentBuildId, namespace when keys are present (empty string)", func(t *testing.T) {
		spec := scaledObjectSpec(map[string]interface{}{
			"endpoint":                "us-east-1.aws.api.temporal.io:7233",
			"namespace":               "", // opt-in sentinel
			"taskQueue":               "my-tq",
			"workerDeploymentName":    "",
			"workerDeploymentBuildId": "",
		})
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		md := spec["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
		assert.Equal(t, twdName, md["workerDeploymentName"])
		assert.Equal(t, buildID, md["workerDeploymentBuildId"])
		assert.Equal(t, "my-temporal-ns", md["namespace"], "namespace must be auto-injected from the Temporal connection")
		// User-set fields are preserved.
		assert.Equal(t, "us-east-1.aws.api.temporal.io:7233", md["endpoint"])
		assert.Equal(t, "my-tq", md["taskQueue"])
	})

	t.Run("does not inject namespace when key is absent", func(t *testing.T) {
		spec := scaledObjectSpec(map[string]interface{}{
			"endpoint":                "us-east-1.aws.api.temporal.io:7233",
			"taskQueue":               "my-tq",
			"workerDeploymentName":    "",
			"workerDeploymentBuildId": "",
			// no namespace key at all
		})
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		md := spec["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
		_, hasNamespace := md["namespace"]
		assert.False(t, hasNamespace, "namespace must not be added when absent (opt-in)")
	})

	t.Run("does not overwrite non-empty user values (webhook rejects, runtime is defensive)", func(t *testing.T) {
		// The validating webhook is the primary line of defence: a WorkerResourceTemplate
		// whose template contains a non-empty workerDeploymentName or workerDeploymentBuildId
		// is rejected at admission. The runtime injection is defensive: if a non-empty value
		// somehow reaches it, the user-provided value is preserved (consistent with the
		// scaleTargetRef pattern where only {} opts in).
		spec := scaledObjectSpec(map[string]interface{}{
			"workerDeploymentName":    "user-set-name",
			"workerDeploymentBuildId": "user-set-build",
		})
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		md := spec["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
		assert.Equal(t, "user-set-name", md["workerDeploymentName"], "runtime must not silently overwrite non-empty user value")
		assert.Equal(t, "user-set-build", md["workerDeploymentBuildId"], "runtime must not silently overwrite non-empty user value")
	})

	t.Run("does not inject when keys are absent", func(t *testing.T) {
		spec := scaledObjectSpec(map[string]interface{}{
			"endpoint":  "us-east-1.aws.api.temporal.io:7233",
			"namespace": "default",
			"taskQueue": "my-tq",
		})
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		md := spec["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
		_, hasName := md["workerDeploymentName"]
		_, hasBuild := md["workerDeploymentBuildId"]
		assert.False(t, hasName, "workerDeploymentName must not be added when absent (opt-in)")
		assert.False(t, hasBuild, "workerDeploymentBuildId must not be added when absent (opt-in)")
	})

	t.Run("does not touch non-temporal triggers", func(t *testing.T) {
		spec := map[string]interface{}{
			"triggers": []interface{}{
				map[string]interface{}{
					"type": "prometheus",
					"metadata": map[string]interface{}{
						"serverAddress":           "http://prom",
						"workerDeploymentName":    "should-stay-untouched",
						"workerDeploymentBuildId": "should-stay-untouched",
					},
				},
				map[string]interface{}{
					"type": "temporal",
					"metadata": map[string]interface{}{
						"workerDeploymentName":    "",
						"workerDeploymentBuildId": "",
					},
				},
			},
		}
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		triggers := spec["triggers"].([]interface{})
		promMd := triggers[0].(map[string]interface{})["metadata"].(map[string]interface{})
		assert.Equal(t, "should-stay-untouched", promMd["workerDeploymentName"], "prometheus trigger must not be modified")
		assert.Equal(t, "should-stay-untouched", promMd["workerDeploymentBuildId"], "prometheus trigger must not be modified")
		tempMd := triggers[1].(map[string]interface{})["metadata"].(map[string]interface{})
		assert.Equal(t, twdName, tempMd["workerDeploymentName"])
		assert.Equal(t, buildID, tempMd["workerDeploymentBuildId"])
	})

	t.Run("scaleTargetRef auto-injection still works for ScaledObject", func(t *testing.T) {
		spec := scaledObjectSpec(map[string]interface{}{
			"workerDeploymentName":    "",
			"workerDeploymentBuildId": "",
		})
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		ref := spec["scaleTargetRef"].(map[string]interface{})
		assert.Equal(t, "my-worker-abc123", ref["name"])
		assert.Equal(t, "Deployment", ref["kind"])
	})

	t.Run("no-op when triggers is absent", func(t *testing.T) {
		spec := map[string]interface{}{
			"minReplicas": 1,
		}
		autoInjectFields(spec, "my-worker-abc123", twdName, buildID, "my-temporal-ns", nil, nil)
		_, hasTriggers := spec["triggers"]
		assert.False(t, hasTriggers)
	})
}

func TestRenderWorkerResourceTemplate(t *testing.T) {
	hpaSpec := map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{}, // opt in to auto-injection
			"minReplicas":    float64(2),
			"maxReplicas":    float64(10),
		},
	}
	rawBytes, err := json.Marshal(hpaSpec)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-hpa",
			Namespace: "default",
			UID:       types.UID("wrt-uid-456"),
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{
				Name: "my-worker",
			},
			Template: runtime.RawExtension{Raw: rawBytes},
		},
	}

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-worker-abc123",
			Namespace: "default",
			UID:       types.UID("test-uid-123"),
		},
	}
	buildID := "abc123"

	obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", false, []string{"HorizontalPodAutoscaler"})
	require.NoError(t, err)

	// Check metadata — name follows the hash-suffix formula
	assert.Equal(t, expectedWorkerResourceTemplateName("my-worker", "my-hpa", "abc123"), obj.GetName())
	assert.Equal(t, "default", obj.GetNamespace())

	// Check selector labels were added
	labels := obj.GetLabels()
	assert.Equal(t, "abc123", labels[BuildIDLabel])
	assert.Equal(t, "my-worker", labels[WorkerDeploymentNameLabel])

	// Check owner reference points to the WRT
	ownerRefs := obj.GetOwnerReferences()
	require.Len(t, ownerRefs, 1)
	assert.Equal(t, "my-hpa", ownerRefs[0].Name)
	assert.Equal(t, "WorkerResourceTemplate", ownerRefs[0].Kind)
	assert.Equal(t, types.UID("wrt-uid-456"), ownerRefs[0].UID)

	// Check scaleTargetRef was auto-injected
	spec, ok := obj.Object["spec"].(map[string]interface{})
	require.True(t, ok)
	ref, ok := spec["scaleTargetRef"].(map[string]interface{})
	require.True(t, ok, "scaleTargetRef should have been auto-injected")
	assert.Equal(t, "my-worker-abc123", ref["name"])
}

func TestRenderWorkerResourceTemplate_StripsTemporalMetricLabelPrefix(t *testing.T) {
	hpaSpec := map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{},
			"minReplicas":    float64(2),
			"maxReplicas":    float64(10),
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name": "approximate_backlog_count",
							"selector": map[string]interface{}{
								"matchLabels": map[string]interface{}{
									"task_type": "Activity",
								},
							},
						},
					},
				},
			},
		},
	}
	rawBytes, err := json.Marshal(hpaSpec)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-hpa",
			Namespace: "default",
			UID:       types.UID("wrt-uid-456"),
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{
				Name: "my-worker",
			},
			Template: runtime.RawExtension{Raw: rawBytes},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"},
	}

	obj, err := RenderWorkerResourceTemplate(wrt, deployment, "abc123", "my-temporal-ns", true, []string{"HorizontalPodAutoscaler"})
	require.NoError(t, err)

	ml := obj.Object["spec"].(map[string]interface{})["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
	assert.Equal(t, "Activity", ml["task_type"])
	assert.Equal(t, "default_my_worker", ml["worker_deployment_name"])
	assert.Equal(t, "abc123", ml["worker_build_id"])
	assert.Equal(t, "my_temporal_ns", ml["namespace"])
	assert.NotContains(t, ml, "temporal_worker_deployment_name")
	assert.NotContains(t, ml, "temporal_worker_build_id")
	assert.NotContains(t, ml, "temporal_namespace")
}

func TestSanitizePrometheusMetricLabelValue(t *testing.T) {
	// The self-hosted reporter replaces each rune outside [A-Za-z0-9_] with '_'.
	// #693: service-e86a427173154a90-db48 must become service_e86a427173154a90_db48.
	assert.Equal(t, "service_e86a427173154a90_db48", sanitizePrometheusMetricLabelValue("service-e86a427173154a90-db48"))
	assert.Equal(t, "default_my_worker_v1", sanitizePrometheusMetricLabelValue("default/my-worker.v1"))
	assert.Equal(t, "my_temporal_ns", sanitizePrometheusMetricLabelValue("my-temporal-ns"))
	assert.Equal(t, "already_safe", sanitizePrometheusMetricLabelValue("already_safe"))
	assert.Equal(t, "a__b", sanitizePrometheusMetricLabelValue("a--b"))
	assert.Equal(t, "", sanitizePrometheusMetricLabelValue(""))
}

func TestRenderWorkerResourceTemplate_SanitizesSelfHostedMetricLabels(t *testing.T) {
	const buildID = "service-e86a427173154a90-db48"
	raw := map[string]interface{}{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				"build": "{{temporal_worker_build_id}}|{{worker_build_id}}",
			},
		},
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{},
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name":     "approximate_backlog_count",
							"selector": map[string]interface{}{"matchLabels": map[string]interface{}{}},
						},
					},
				},
			},
			"triggers": []interface{}{
				map[string]interface{}{
					"type": "temporal",
					"metadata": map[string]interface{}{
						"workerDeploymentName":    "",
						"workerDeploymentBuildId": "",
						"namespace":               "",
					},
				},
			},
		},
	}
	rawBytes, err := json.Marshal(raw)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-scaledobject",
			Namespace: "default",
			UID:       types.UID("wrt-uid-693"),
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: rawBytes},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"},
	}

	t.Run("self-hosted selectors match the prometheus reporter", func(t *testing.T) {
		obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", true, []string{"ScaledObject"})
		require.NoError(t, err)

		ml := obj.Object["spec"].(map[string]interface{})["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "default_my_worker", ml["worker_deployment_name"])
		assert.Equal(t, "service_e86a427173154a90_db48", ml["worker_build_id"])
		assert.Equal(t, "my_temporal_ns", ml["namespace"])

		assert.Equal(t, "{{temporal_worker_build_id}}|service_e86a427173154a90_db48", obj.GetAnnotations()["build"])

		md := obj.Object["spec"].(map[string]interface{})["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
		assert.Equal(t, "default/my-worker", md["workerDeploymentName"])
		assert.Equal(t, buildID, md["workerDeploymentBuildId"])
		assert.Equal(t, "my-temporal-ns", md["namespace"])
	})

	t.Run("cloud selectors keep hyphens", func(t *testing.T) {
		obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", false, []string{"ScaledObject"})
		require.NoError(t, err)

		ml := obj.Object["spec"].(map[string]interface{})["metrics"].([]interface{})[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
		assert.Equal(t, "default_my-worker", ml["temporal_worker_deployment_name"])
		assert.Equal(t, buildID, ml["temporal_worker_build_id"])
		assert.Equal(t, "my-temporal-ns", ml["temporal_namespace"])
		assert.Equal(t, buildID+"|{{worker_build_id}}", obj.GetAnnotations()["build"])
	})
}

func TestRenderWorkerResourceTemplate_MetricTemplateVars(t *testing.T) {
	const buildID = "abc123"
	query := `max(temporal_slot_utilization{temporal_worker_deployment_name="{{temporal_worker_deployment_name}}",temporal_worker_build_id="{{temporal_worker_build_id}}",temporal_namespace="{{temporal_namespace}}"})`
	raw := map[string]interface{}{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				"example.com/build": "{{temporal_worker_build_id}}",
			},
		},
		"spec": map[string]interface{}{
			"scaleTargetRef":  map[string]interface{}{},
			"minReplicaCount": float64(1),
			"triggers": []interface{}{
				map[string]interface{}{
					"type": "temporal",
					"metadata": map[string]interface{}{
						"taskQueue":               "my-tq",
						"workerDeploymentName":    "",
						"workerDeploymentBuildId": "",
						"namespace":               "",
					},
				},
				map[string]interface{}{
					"type": "prometheus",
					"metadata": map[string]interface{}{
						"serverAddress": "http://prometheus:9090",
						"query":         query,
						"threshold":     "0.7",
					},
				},
			},
		},
	}
	rawBytes, err := json.Marshal(raw)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-scaledobject",
			Namespace: "default",
			UID:       types.UID("wrt-uid-789"),
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: rawBytes},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"},
	}

	obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", false, []string{"ScaledObject"})
	require.NoError(t, err)

	annotations := obj.GetAnnotations()
	assert.Equal(t, buildID, annotations["example.com/build"])

	spec := obj.Object["spec"].(map[string]interface{})
	assert.Equal(t, float64(1), spec["minReplicaCount"])
	triggers := spec["triggers"].([]interface{})

	temporalMD := triggers[0].(map[string]interface{})["metadata"].(map[string]interface{})
	assert.Equal(t, "default/my-worker", temporalMD["workerDeploymentName"])
	assert.Equal(t, buildID, temporalMD["workerDeploymentBuildId"])
	assert.Equal(t, "my-temporal-ns", temporalMD["namespace"])
	assert.Equal(t, "my-tq", temporalMD["taskQueue"])

	promMD := triggers[1].(map[string]interface{})["metadata"].(map[string]interface{})
	assert.Equal(t, `max(temporal_slot_utilization{temporal_worker_deployment_name="default_my-worker",temporal_worker_build_id="abc123",temporal_namespace="my-temporal-ns"})`, promMD["query"])
	assert.Equal(t, "0.7", promMD["threshold"])
	assert.Equal(t, "http://prometheus:9090", promMD["serverAddress"])
}

// A DatadogPodAutoscaler takes its target in spec.targetRef and filters Datadog metrics with a
// query string, so it relies on the targetRef injection and the per-version query tokens.
func TestRenderWorkerResourceTemplate_DatadogPodAutoscaler(t *testing.T) {
	const buildID = "abc123"
	query := "avg:temporal_cloud_v1_approximate_backlog_count{temporal_worker_deployment_name:{{temporal_worker_deployment_name}},temporal_worker_build_id:{{temporal_worker_build_id}},temporal_namespace:{{temporal_namespace}}}"
	raw := map[string]interface{}{
		"apiVersion": "datadoghq.com/v1alpha2",
		"kind":       "DatadogPodAutoscaler",
		"spec": map[string]interface{}{
			"targetRef":   map[string]interface{}{},
			"owner":       "Local",
			"constraints": map[string]interface{}{"minReplicas": float64(1), "maxReplicas": float64(10)},
			"objectives": []interface{}{
				map[string]interface{}{
					"type": "CustomQuery",
					"customQuery": map[string]interface{}{
						"request": map[string]interface{}{
							"queries": []interface{}{
								map[string]interface{}{
									"name":    "backlog",
									"source":  "Metrics",
									"metrics": map[string]interface{}{"query": query},
								},
							},
						},
						"value":  map[string]interface{}{"type": "AbsoluteValue", "absoluteValue": "10"},
						"window": "5m",
					},
				},
			},
		},
	}
	rawBytes, err := json.Marshal(raw)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "my-dpa", Namespace: "default", UID: types.UID("wrt-uid-dpa")},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: rawBytes},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"},
	}

	obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", false, []string{"DatadogPodAutoscaler"})
	require.NoError(t, err)

	spec := obj.Object["spec"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"name":       "my-worker-abc123",
	}, spec["targetRef"])
	assert.Equal(t, "Local", spec["owner"])

	objective := spec["objectives"].([]interface{})[0].(map[string]interface{})
	request := objective["customQuery"].(map[string]interface{})["request"].(map[string]interface{})
	metrics := request["queries"].([]interface{})[0].(map[string]interface{})["metrics"].(map[string]interface{})
	assert.Equal(t, "avg:temporal_cloud_v1_approximate_backlog_count{temporal_worker_deployment_name:default_my-worker,temporal_worker_build_id:abc123,temporal_namespace:my-temporal-ns}", metrics["query"])
}

func TestRenderWorkerResourceTemplate_MetricTemplateVarsStripPrefix(t *testing.T) {
	const buildID = "abc123"
	query := `max(temporal_slot_utilization{worker_deployment_name="{{worker_deployment_name}}",worker_build_id="{{worker_build_id}}",namespace="{{namespace}}",temporal_namespace="{{temporal_namespace}}"})`
	raw := map[string]interface{}{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{},
			"triggers": []interface{}{
				map[string]interface{}{
					"type": "prometheus",
					"metadata": map[string]interface{}{
						"query": query,
					},
				},
			},
		},
	}
	rawBytes, err := json.Marshal(raw)
	require.NoError(t, err)

	wrt := &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-scaledobject",
			Namespace: "default",
			UID:       types.UID("wrt-uid-789"),
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: rawBytes},
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"},
	}

	obj, err := RenderWorkerResourceTemplate(wrt, deployment, buildID, "my-temporal-ns", true, []string{"ScaledObject"})
	require.NoError(t, err)

	promMD := obj.Object["spec"].(map[string]interface{})["triggers"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})
	assert.Equal(t, `max(temporal_slot_utilization{worker_deployment_name="default_my_worker",worker_build_id="abc123",namespace="my_temporal_ns",temporal_namespace="{{temporal_namespace}}"})`, promMD["query"])
}

func TestSubstituteMetricTemplateVars(t *testing.T) {
	vars := map[string]string{
		"temporal_worker_deployment_name": "default_my-worker",
		"temporal_worker_build_id":        "abc123",
		"temporal_namespace":              "my-ns",
	}

	t.Run("replaces only the exact token", func(t *testing.T) {
		obj := map[string]interface{}{
			"query": "{{temporal_worker_build_id}}-{{temporal_worker_build_id}}-{{ temporal_worker_build_id }}-{{nope}}",
		}
		substituteMetricTemplateVars(obj, vars)
		assert.Equal(t, "abc123-abc123-{{ temporal_worker_build_id }}-{{nope}}", obj["query"])
	})

	t.Run("leaves strings without tokens unchanged", func(t *testing.T) {
		obj := map[string]interface{}{
			"nested": []interface{}{"plain", map[string]interface{}{"k": "still-plain"}},
		}
		substituteMetricTemplateVars(obj, vars)
		assert.Equal(t, "plain", obj["nested"].([]interface{})[0])
		assert.Equal(t, "still-plain", obj["nested"].([]interface{})[1].(map[string]interface{})["k"])
	})

	t.Run("does not rewrite non-strings or map keys", func(t *testing.T) {
		obj := map[string]interface{}{
			"{{temporal_worker_build_id}}": float64(1),
			"flag":                         true,
		}
		substituteMetricTemplateVars(obj, vars)
		assert.Equal(t, float64(1), obj["{{temporal_worker_build_id}}"])
		assert.True(t, obj["flag"].(bool))
	})
}

func TestScalesFromZero(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "KEDA with minReplicaCount 0",
			raw: `{
				"apiVersion": "keda.sh/v1alpha1",
				"kind": "ScaledObject",
				"spec": {"scaleTargetRef": {}, "minReplicaCount": 0}
			}`,
			want: true,
		},
		{
			name: "KEDA with minReplicaCount unset",
			raw: `{
				"apiVersion": "keda.sh/v1alpha1",
				"kind": "ScaledObject",
				"spec": {"scaleTargetRef": {}}
			}`,
			want: true,
		},
		{
			name: "KEDA with minReplicaCount 1",
			raw: `{
				"apiVersion": "keda.sh/v1alpha1",
				"kind": "ScaledObject",
				"spec": {"scaleTargetRef": {}, "minReplicaCount": 1}
			}`,
			want: false,
		},
		{
			name: "HPA with minReplicas 0",
			raw: `{
				"apiVersion": "autoscaling/v2",
				"kind": "HorizontalPodAutoscaler",
				"spec": {"scaleTargetRef": {}, "minReplicas": 0, "maxReplicas": 5}
			}`,
			want: true,
		},
		{
			name: "HPA with minReplicas unset",
			raw: `{
				"apiVersion": "autoscaling/v2",
				"kind": "HorizontalPodAutoscaler",
				"spec": {"scaleTargetRef": {}, "maxReplicas": 5}
			}`,
			want: false,
		},
		{
			name: "HPA with minReplicas 2",
			raw: `{
				"apiVersion": "autoscaling/v2",
				"kind": "HorizontalPodAutoscaler",
				"spec": {"scaleTargetRef": {}, "minReplicas": 2, "maxReplicas": 5}
			}`,
			want: false,
		},
		{
			name: "unknown kind with a 0 minimum",
			raw: `{
				"apiVersion": "example.com/v1",
				"kind": "Scaler",
				"spec": {"scaleTargetRef": {}, "minReplicaCount": 0}
			}`,
			want: false,
		},
		{
			name: "PodDisruptionBudget",
			raw: `{
				"apiVersion": "policy/v1",
				"kind": "PodDisruptionBudget",
				"spec": {"minAvailable": 1}
			}`,
			want: false,
		},
		{name: "invalid JSON", raw: `{`, want: false},
		{name: "empty", raw: ``, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ScalesFromZero([]byte(tt.raw)))
		})
	}
}

func TestHasScaleTarget(t *testing.T) {
	t.Run("detects the sentinel in a KEDA ScaledObject", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "keda.sh/v1alpha1",
			"kind": "ScaledObject",
			"spec": {
				"scaleTargetRef": {},
				"minReplicaCount": 1,
				"triggers": [
					{"type": "temporal", "metadata": {"workerDeploymentName": "", "workerDeploymentBuildId": ""}}
				]
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("detects the sentinel in an HPA", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"spec": {
				"scaleTargetRef": {},
				"minReplicas": 2,
				"maxReplicas": 10
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("detects a pre-populated scaleTargetRef", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"spec": {
				"scaleTargetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": "some-other-deployment"},
				"minReplicas": 2,
				"maxReplicas": 10
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("detects a scaleTargetRef nested deeper in the spec", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "example.io/v1",
			"kind": "CustomScaler",
			"spec": {
				"scaling": {
					"target": {
						"scaleTargetRef": {}
					}
				}
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("detects a scaleTargetRef inside an array element", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "keda.sh/v1alpha1",
			"kind": "ScaledObject",
			"spec": {
				"triggers": [
					{"type": "cpu"},
					{"type": "temporal", "scaleTargetRef": {}}
				]
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("returns false for a PodDisruptionBudget", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "policy/v1",
			"kind": "PodDisruptionBudget",
			"spec": {
				"minAvailable": 1,
				"selector": {"matchLabels": {}}
			}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	// A VPA does not drive replica count, so it is kept until the versioned Deployment is deleted.
	t.Run("returns false for a VerticalPodAutoscaler", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "autoscaling.k8s.io/v1",
			"kind": "VerticalPodAutoscaler",
			"spec": {
				"targetRef": {},
				"updatePolicy": {"updateMode": "Initial"}
			}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	// A DatadogPodAutoscaler names its target in spec.targetRef like a VPA, but it drives
	// replica count, so it is removed at sunset like an HPA.
	t.Run("returns true for a DatadogPodAutoscaler", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "datadoghq.com/v1alpha2",
			"kind": "DatadogPodAutoscaler",
			"spec": {
				"targetRef": {},
				"owner": "Local",
				"constraints": {"minReplicas": 1, "maxReplicas": 10}
			}
		}`)
		assert.True(t, HasScaleTarget(raw))
	})

	t.Run("returns false for a DatadogPodAutoscaler that did not opt in", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "datadoghq.com/v1alpha2",
			"kind": "DatadogPodAutoscaler",
			"spec": {
				"owner": "Local",
				"constraints": {"minReplicas": 1, "maxReplicas": 10}
			}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	t.Run("returns false for a DatadogPodAutoscaler kind in another API group", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "example.com/v1",
			"kind": "DatadogPodAutoscaler",
			"spec": {"targetRef": {}}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	t.Run("returns false for an HPA that did not opt in", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"spec": {
				"minReplicas": 2,
				"maxReplicas": 10
			}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	t.Run("returns false when the template is unparseable", func(t *testing.T) {
		raw := []byte(`{"apiVersion": "autoscaling/v2", "spec": {`)
		assert.False(t, HasScaleTarget(raw))
	})

	t.Run("returns false when the template is empty", func(t *testing.T) {
		assert.False(t, HasScaleTarget(nil))
	})

	t.Run("returns false when the template has no spec", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"metadata": {"name": "no-spec"}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})

	t.Run("ignores a scaleTargetRef outside spec", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "policy/v1",
			"kind": "PodDisruptionBudget",
			"metadata": {"annotations": {"scaleTargetRef": "not-a-real-target"}},
			"spec": {"minAvailable": 1}
		}`)
		assert.False(t, HasScaleTarget(raw))
	})
}

func TestRenderWorkerResourceTemplate_RejectsKindOutsideAllowList(t *testing.T) {
	hpaObject := func() map[string]interface{} {
		return map[string]interface{}{
			"apiVersion": "autoscaling/v2",
			"kind":       "HorizontalPodAutoscaler",
			"spec": map[string]interface{}{
				"scaleTargetRef": map[string]interface{}{},
				"minReplicas":    float64(2),
				"maxReplicas":    float64(10),
			},
		}
	}
	renderWRT := func(t *testing.T, embeddedObj map[string]interface{}, allowedKinds []string) (*unstructured.Unstructured, error) {
		t.Helper()
		rawBytes, err := json.Marshal(embeddedObj)
		require.NoError(t, err)
		wrt := &temporaliov1alpha1.WorkerResourceTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "my-wrt", Namespace: "default"},
			Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
				WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
				Template:            runtime.RawExtension{Raw: rawBytes},
			},
		}
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "my-worker-abc123", Namespace: "default"}}
		return RenderWorkerResourceTemplate(wrt, deployment, "abc123", "my-temporal-ns", false, allowedKinds)
	}

	deploymentKind := map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"spec":       map[string]interface{}{},
	}

	obj, err := renderWRT(t, deploymentKind, []string{"HorizontalPodAutoscaler"})
	require.Error(t, err)
	assert.Nil(t, obj)
	assert.Contains(t, err.Error(), "spec validation failed")
	assert.Contains(t, err.Error(), "not in the allowed list")

	obj, err = renderWRT(t, hpaObject(), nil)
	require.Error(t, err, "empty allow list must reject every kind (deny-all)")
	assert.Nil(t, obj)
	assert.Contains(t, err.Error(), "not in the allowed list")

	obj, err = renderWRT(t, hpaObject(), []string{"HorizontalPodAutoscaler"})
	require.NoError(t, err)
	require.NotNil(t, obj)
	assert.Equal(t, "HorizontalPodAutoscaler", obj.GetKind())
}
