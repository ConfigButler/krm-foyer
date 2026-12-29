package main

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var start = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// bench is an operator with a cluster of its own, a clock a test moves, and the statuses it
// wrote.
type bench struct {
	*operator
	cluster *fake.Clientset
	now     time.Time
	written []status
	refuse  error
}

func newBench(objects ...runtime.Object) *bench {
	b := &bench{cluster: fake.NewClientset(objects...), now: start}
	b.operator = &operator{
		cluster: b.cluster, pace: time.Second, now: func() time.Time { return b.now },
		writeStatus: func(_ context.Context, r *request) error {
			if b.refuse != nil {
				return b.refuse
			}
			b.written = append(b.written, *r.Status.deepCopy())
			return nil
		},
	}
	return b
}

func ask(name, uid, size string) *request {
	return &request{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "environments", UID: types.UID("uid-" + uid), Generation: 1},
		Spec:       spec{Requester: "oidc:alice@example.com", Size: size},
	}
}

// settle reconciles r until there is nothing left to wait for, moving the clock as it is told to.
func (b *bench) settle(t *testing.T, r *request) {
	t.Helper()
	for range 10 {
		again, err := b.reconcile(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		if again == 0 && r.done() {
			return
		}
		b.now = b.now.Add(again)
	}
	t.Fatalf("still not settled: %+v", r.Status)
}

func (b *bench) said(r *request, kind string) string {
	c := r.condition(kind)
	if c == nil {
		return "nothing"
	}
	return string(c.Status) + " " + c.Reason
}

func (b *bench) owners(t *testing.T, ns string) []rbacv1.RoleBinding {
	t.Helper()
	l, err := b.cluster.RbacV1().RoleBindings(ns).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// An accepted request goes through every stage in order, each written down before the next
// begins, and ends in a namespace that is its requester's alone.
func TestReady(t *testing.T) {
	b := newBench()
	r := ask("shop", "1", "small")
	b.settle(t, r)

	if len(b.written) != 2 || len(b.written[0].Conditions) != 1 || b.written[0].Namespace != "" {
		t.Fatalf("wrote %+v, want the decision and then the outcome", b.written)
	}
	if b.said(r, accepted) != "True WithinLimits" || b.said(r, ready) != "True Created" || r.Status.Namespace != "env-shop" {
		t.Fatalf("status = %+v", r.Status)
	}
	ns, err := b.cluster.CoreV1().Namespaces().Get(t.Context(), "env-shop", metav1.GetOptions{})
	if err != nil || ns.Annotations[requestUID] != "uid-1" {
		t.Fatalf("%v %v", ns, err)
	}
	owners := b.owners(t, "env-shop")
	if len(owners) != 1 || owners[0].RoleRef.Kind != "ClusterRole" || owners[0].RoleRef.Name != "environment-owner" ||
		len(owners[0].Subjects) != 1 || owners[0].Subjects[0].Kind != "User" || owners[0].Subjects[0].Name != "oidc:alice@example.com" {
		t.Fatalf("owners = %+v", owners)
	}
}

// The work takes at least the pace, however often the request is looked at meanwhile, and at
// most a second more. What is looked at is what the API server stored, whose times have no
// fractions: wherever in a second the decision falls, the pace is kept.
func TestThePace(t *testing.T) {
	for _, into := range []time.Duration{0, time.Millisecond, 500 * time.Millisecond, 999 * time.Millisecond} {
		b := newBench()
		b.now = b.now.Add(into)
		decided := b.now
		r := ask("shop", "1", "small")
		if again, err := b.reconcile(t.Context(), r); err != nil || again != b.pace {
			t.Fatalf("decided %v into a second: look again in %v, %v", into, again, err)
		}
		for _, after := range []time.Duration{0, b.pace / 2, b.pace - time.Millisecond} {
			b.now = decided.Add(after)
			r = stored(t, r)
			again, err := b.reconcile(t.Context(), r)
			if err != nil || again <= 0 || len(b.cluster.Actions()) != 0 {
				t.Fatalf("decided %v into a second, %v after: look again in %v, %v, with %v", into, after, again, err, b.cluster.Actions())
			}
		}
		b.settle(t, stored(t, r))
		if took := b.now.Sub(decided); took < b.pace || took > b.pace+time.Second {
			t.Errorf("decided %v into a second: took %v, want %v and at most a second more", into, took, b.pace)
		}
	}
}

// stored is r as it comes back from the API server, by the conversions main.go uses.
func stored(t *testing.T, r *request) *request {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
	if err != nil {
		t.Fatal(err)
	}
	back := &request{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u, back); err != nil {
		t.Fatal(err)
	}
	return back
}

// Nothing is made before the decision is stored: an operator that stopped in between would
// leave an environment nobody was told about.
func TestTheDecisionIsStoredFirst(t *testing.T) {
	b := newBench()
	b.refuse = errors.New("the API server is away")
	r := ask("shop", "1", "small")
	if _, err := b.reconcile(t.Context(), r); err == nil {
		t.Fatal("a status that was not stored passed for one that was")
	}
	if n := len(b.cluster.Actions()); n != 0 {
		t.Fatalf("%d calls made something before the decision was stored", n)
	}
}

// A rejected request gets nothing, and stays rejected.
func TestRejected(t *testing.T) {
	b := newBench()
	r := ask("shop", "1", "large")
	b.settle(t, r)
	b.settle(t, r)
	if b.said(r, accepted) != "False TooLarge" || b.said(r, ready) != "nothing" || r.Status.Namespace != "" {
		t.Fatalf("status = %+v", r.Status)
	}
	if len(b.written) != 1 || len(b.cluster.Actions()) != 0 {
		t.Fatalf("%d writes, and %v in the cluster", len(b.written), b.cluster.Actions())
	}
}

// A namespace that was there before is not the requester's to have, whoever made it: another
// request of the same name included. The request fails, and nobody is let in.
func TestANamespaceThatIsNotOurs(t *testing.T) {
	for name, annotations := range map[string]map[string]string{
		"somebody's": nil, "another request's": {requestUID: "uid-0"}, "unmarked": {requestUID: ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "env-shop", Annotations: annotations}})
			r := ask("shop", "1", "small")
			b.settle(t, r)
			if b.said(r, accepted) != "True WithinLimits" || b.said(r, ready) != "False NameTaken" || r.Status.Namespace != "" {
				t.Fatalf("status = %+v", r.Status)
			}
			if n := len(b.owners(t, "env-shop")); n != 0 {
				t.Fatalf("%d people were let into it", n)
			}
		})
	}
}

// Stopped after any one of its writes and started again, with a cache as old as before that
// write, the operator ends in the same place, with one namespace and one owner.
func TestARestartResumes(t *testing.T) {
	for stop := range 4 {
		b := newBench()
		stored := ask("shop", "1", "small")
		writes := 0
		gone := errors.New("stopped")
		b.cluster.PrependReactor("create", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			if writes == stop {
				return true, nil, gone
			}
			writes++
			return false, nil, nil
		})
		save := func(_ context.Context, r *request) error {
			if writes == stop {
				return gone
			}
			writes++
			stored.Status = *r.Status.deepCopy()
			return nil
		}
		b.writeStatus = save
		// Until it stops; each round reads what is stored, as after a restart.
		for {
			again, err := b.reconcile(t.Context(), stored.deepCopy())
			if errors.Is(err, gone) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b.now = b.now.Add(again)
		}
		stop = -1
		b.settle(t, &request{ObjectMeta: stored.ObjectMeta, Spec: stored.Spec, Status: *stored.Status.deepCopy()})
		if b.said(stored, ready) != "True Created" || len(b.owners(t, "env-shop")) != 1 {
			t.Fatalf("status = %+v, owners = %+v", stored.Status, b.owners(t, "env-shop"))
		}
	}
}

// The API server being away is not an outcome: nothing is written, and it is tried again.
func TestAFailureThatMayPassIsNoOutcome(t *testing.T) {
	for _, verb := range []string{"namespaces", "rolebindings"} {
		b := newBench()
		away := true
		b.cluster.PrependReactor("create", verb, func(clienttesting.Action) (bool, runtime.Object, error) {
			return away, nil, apierrors.NewInternalError(errors.New("etcd"))
		})
		r := ask("shop", "1", "small")
		var err error
		for range 3 {
			var again time.Duration
			again, err = b.reconcile(t.Context(), r)
			b.now = b.now.Add(again)
		}
		if err == nil || b.said(r, ready) != "nothing" {
			t.Fatalf("%s: %v, status = %+v", verb, err, r.Status)
		}
		away = false
		b.settle(t, r)
		if b.said(r, ready) != "True Created" {
			t.Fatalf("%s: status = %+v", verb, r.Status)
		}
	}
}
