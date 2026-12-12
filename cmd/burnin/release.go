package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const releaseUsage = `burnin release — return a node a failed run held out of service

USAGE
  burnin release [--kubeconfig PATH] <node> [<node>...]

A BurnInRun with spec.onFailure keeps the nodes it failed cordoned or tainted,
and records that on the node as the burnin.<domain>/failure-hold annotation.
This command asks the operator to clear it, by setting the
burnin.<domain>/release-hold annotation: the operator then restores the
schedulability the run found, removes the taint and label the hold added, and
removes both annotations. Run it once the node has been repaired or cleared.

A node with no failure hold is reported and left untouched.
`

func runRelease(args []string) error {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, releaseUsage) }
	kubeconfig := fs.String("kubeconfig", "", "path to a kubeconfig (default: in-cluster, then $KUBECONFIG, then ~/.kube/config)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return fmt.Errorf("release: name at least one node")
	}
	c, err := newClient(*kubeconfig)
	if err != nil {
		return err
	}
	return requestRelease(context.Background(), c, os.Stdout, time.Now(), fs.Args())
}

// requestRelease sets the release annotation on every named node that carries
// a failure hold. The operator does the release itself, so there is exactly one
// implementation of "undo what the hold did".
func requestRelease(ctx context.Context, c client.Client, out io.Writer, now time.Time, nodes []string) error {
	var firstErr error
	for _, name := range nodes {
		var node corev1.Node
		if err := c.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			fmt.Fprintf(out, "%s: %v\n", name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		hold, held := node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]
		if !held {
			fmt.Fprintf(out, "%s: no failure hold; nothing to release\n", name)
			continue
		}
		patch := client.MergeFrom(node.DeepCopy())
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()] = now.UTC().Format(time.RFC3339)
		if err := c.Patch(ctx, &node, patch); err != nil {
			fmt.Fprintf(out, "%s: %v\n", name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		fmt.Fprintf(out, "%s: release requested (hold: %s)\n", name, hold)
	}
	return firstErr
}
