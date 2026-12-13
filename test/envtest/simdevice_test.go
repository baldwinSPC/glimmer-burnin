package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
)

// #771: the operator, from plan to verdict, on a simulated node of every
// supported part. The node carries what that part's device plugin publishes
// (labels under the vendor's domain, the vendor's extended resource) and NFD's
// PCI label for it; the NodeFingerprint reconciler reads the vendor (and the
// catalogued part) off them; the run resolves that
// vendor's image and requests the board; the pod "prints" what a soak on that
// board would; and the thresholds and the fold's deviceCount decide.
//
// The scheduler and kubelet are not here — that is test/e2e — so a lost device
// is the runner reporting one device fewer, not a pod the scheduler refused.
func TestTheOperatorJudgesEverySimulatedPart(t *testing.T) {
	const (
		imageNVIDIA = "registry.invalid/thermal-soak:nvidia"
		imageAMD    = "registry.invalid/thermal-soak:amd"
	)
	for _, p := range simdevice.Parts {
		t.Run(p.Name, func(t *testing.T) {
			ns := newNamespace(t)
			nodeName := nodeName(t, p.Name)
			node := newNode(t, nodeName)
			for k, v := range p.Labels() {
				node.Labels[k] = v
			}
			for k, v := range p.NFDLabels() {
				node.Labels[k] = v
			}
			if err := admin.Update(context.Background(), node); err != nil {
				t.Fatalf("label node: %v", err)
			}
			board := resource.MustParse(fmt.Sprint(p.GPUs))
			node.Status.Capacity = corev1.ResourceList{corev1.ResourceName(p.Resource()): board}
			node.Status.Allocatable = corev1.ResourceList{corev1.ResourceName(p.Resource()): board}
			if err := admin.Status().Update(context.Background(), node); err != nil {
				t.Fatalf("advertise %s: %v", p.Resource(), err)
			}

			fpr := &controller.NodeFingerprintReconciler{Client: admin, Scheme: scheme, APIReader: admin, Namespace: ns}
			if _, err := fpr.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: nodeName}}); err != nil {
				t.Fatalf("fingerprint %s: %v", nodeName, err)
			}

			cases := []struct {
				fault simdevice.Fault
				want  burninv1alpha1.RunPhase
			}{
				{"", burninv1alpha1.RunPassed},
				{simdevice.Throttle, burninv1alpha1.RunFailed},
			}
			if p.GPUs > 1 {
				// A one-device node with its only device gone is a Skip, which
				// cmd/burnin's simulated run covers; this driver settles on the
				// four terminal phases only.
				cases = append(cases, struct {
					fault simdevice.Fault
					want  burninv1alpha1.RunPhase
				}{simdevice.LostDevice, burninv1alpha1.RunFailed})
			}
			for i, c := range cases {
				var faults []simdevice.Fault
				if c.fault != "" {
					faults = append(faults, c.fault)
				}
				sim, err := simdevice.Build(t.TempDir(), p, faults...)
				if err != nil {
					t.Fatal(err)
				}
				stdout, code, err := sim.Stdout("thermal-soak")
				if err != nil {
					t.Fatal(err)
				}

				testName, runName, profName := fmt.Sprintf("soak-%d", i), fmt.Sprintf("run-%d", i), fmt.Sprintf("acceptance-%d", i)
				create(t,
					&burninv1alpha1.BurnInTest{
						ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: ns},
						Spec: burninv1alpha1.BurnInTestSpec{
							Kind:            burninv1alpha1.KindThermalSoak,
							DurationSeconds: 60,
							Runner: &burninv1alpha1.RunnerSpec{ImagesByVendor: []burninv1alpha1.VendorImage{
								{Vendor: "nvidia", Image: imageNVIDIA},
								{Vendor: "amd", Image: imageAMD},
							}},
							Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
								corev1.ResourceName(p.Resource()): board,
							}},
							Thresholds: []burninv1alpha1.Threshold{
								{Metric: "deviceCount", Comparison: burninv1alpha1.EQ, Value: fmt.Sprint(p.GPUs)},
								{Metric: "miscompares", Comparison: burninv1alpha1.EQ, Value: "0"},
								{Metric: "eccErrors", Comparison: burninv1alpha1.EQ, Value: "0",
									Applicability: burninv1alpha1.RequiredIfMeasurable},
							},
						},
					},
					profile(ns, profName, nil, burninv1alpha1.ProfileTest{TestRef: testName}),
					runFor(ns, runName, profName, []string{nodeName}, nil),
				)

				d := newDriver(t, ns).script(testName, script{stdout: stdout, exitCode: int32(code)})
				d.reconcilerOver(admin).FingerprintNamespace = ns
				run := d.run(runName, 12)

				wantImage := imageNVIDIA
				if p.Vendor() == "amd" {
					wantImage = imageAMD
				}
				var images []string
				for _, pod := range d.seen {
					c := pod.Spec.Containers[0]
					images = append(images, c.Image)
					if q := c.Resources.Limits[corev1.ResourceName(p.Resource())]; q.Cmp(board) != 0 {
						t.Errorf("%v: pod asked for %s %s, want the board, %d", c.Name, q.String(), p.Resource(), p.GPUs)
					}
				}
				if len(images) == 0 || strings.Join(images, ",") != strings.Repeat(wantImage+",", len(images)-1)+wantImage {
					t.Errorf("fault %q: pods ran %v, want %s — the vendor was not resolved from the fingerprint", c.fault, images, wantImage)
				}
				if run.Status.Phase != c.want {
					t.Errorf("fault %q: phase %s, want %s: %s", c.fault, run.Status.Phase, c.want, summarise(run))
				}
			}
		})
	}
}
