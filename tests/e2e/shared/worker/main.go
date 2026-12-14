// Temporal worker the e2e suites deploy through a WorkerDeployment.
//
// It reads the env vars the controller injects into each versioned Deployment's pods
// (TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE, TEMPORAL_DEPLOYMENT_NAME, TEMPORAL_WORKER_BUILD_ID) plus
// TEMPORAL_TASK_QUEUE from the pod template and polls as a versioned worker whose workflows are
// pinned by default.
package main

import (
	"log"
	"net/http"
	"os"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/envconfig"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// WaitForSignal is open and idle until it receives the "release" signal. Pinned to the version it
// started on, it keeps that version Draining after a rollout without putting tasks on its queue.
func WaitForSignal(ctx workflow.Context) (string, error) {
	workflow.GetSignalChannel(ctx, "release").Receive(ctx, nil)
	return "released", nil
}

func main() {
	env := map[string]string{}
	for _, key := range []string{"TEMPORAL_TASK_QUEUE", "TEMPORAL_DEPLOYMENT_NAME", "TEMPORAL_WORKER_BUILD_ID"} {
		if env[key] = os.Getenv(key); env[key] == "" {
			log.Fatalf("%s is not set", key)
		}
	}

	opts, err := envconfig.LoadDefaultClientOptions()
	if err != nil {
		log.Fatal(err)
	}
	opts.Identity = os.Getenv("HOSTNAME")
	c, err := client.Dial(opts)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	w := worker.New(c, env["TEMPORAL_TASK_QUEUE"], worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version: worker.WorkerDeploymentVersion{
				DeploymentName: env["TEMPORAL_DEPLOYMENT_NAME"],
				BuildID:        env["TEMPORAL_WORKER_BUILD_ID"],
			},
			DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
		},
	})
	w.RegisterWorkflow(WaitForSignal)

	go func() {
		log.Fatal(http.ListenAndServe(":8080", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(http.StatusOK)
		})))
	}()
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatal(err)
	}
}
