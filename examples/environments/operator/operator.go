package main

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// accepted is the decision and ready the outcome of the work that follows it. A request
	// without the first is waiting for a decision, and one accepted without the second is
	// being worked on.
	accepted = "Accepted"
	ready    = "Ready"

	// requestUID marks an environment with the request it was made for. The name is not
	// enough: a request can be deleted and another made under the same name.
	requestUID = "environments.krm-foyer.example/request-uid"

	// ownerRole is what a requester may do in their environment (../manifests.yaml).
	ownerRole = "environment-owner"
)

// request is an EnvironmentRequest (../manifests.yaml).
type request struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   spec   `json:"spec"`
	Status status `json:"status,omitzero"`
}

type spec struct {
	Requester string `json:"requester"`
	Size      string `json:"size"`
	Purpose   string `json:"purpose,omitempty"`
}

type status struct {
	Namespace  string             `json:"namespace,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

func (s *status) deepCopy() *status {
	return &status{Namespace: s.Namespace, Conditions: append([]metav1.Condition(nil), s.Conditions...)}
}

func (r *request) deepCopy() *request {
	return &request{TypeMeta: r.TypeMeta, ObjectMeta: *r.DeepCopy(), Spec: r.Spec, Status: *r.Status.deepCopy()}
}

func (r *request) condition(kind string) *metav1.Condition {
	return meta.FindStatusCondition(r.Status.Conditions, kind)
}

// done says that a request has its final answer: it was rejected, or the work on it ended.
func (r *request) done() bool {
	return meta.IsStatusConditionFalse(r.Status.Conditions, accepted) || r.condition(ready) != nil
}

// operator answers requests for environments. It keeps nothing in memory: what a request's
// status says, and whose mark a namespace has, is all it goes by. So it can stop anywhere and
// go on after a restart, and two of them at once make one environment.
type operator struct {
	cluster kubernetes.Interface
	// writeStatus stores r's status, and fails if r changed since it was read.
	writeStatus func(ctx context.Context, r *request) error
	// pace is how long the work on an accepted request takes at least. Making a namespace is
	// quicker than anyone can see, and real work is not.
	pace time.Duration
	now  func() time.Time
}

// reconcile takes r one step further, and says how long to wait before the next. An error is a
// failure that may pass, and the step is to be tried again; it is never written down as an
// outcome.
func (o *operator) reconcile(ctx context.Context, r *request) (time.Duration, error) {
	if r.done() {
		return 0, nil
	}
	decision := r.condition(accepted)
	if decision == nil {
		return o.decide(ctx, r)
	}
	// Kubernetes stores times in whole seconds, so the decision was up to a second later than it says.
	if left := decision.LastTransitionTime.Add(o.pace + time.Second).Sub(o.now()); left > 0 {
		return left, nil
	}
	return 0, o.provide(ctx, r)
}

// decide stores the decision before any work on it begins, so that whatever exists in the
// cluster belongs to a request that says it was accepted.
func (o *operator) decide(ctx context.Context, r *request) (time.Duration, error) {
	if r.Spec.Size != "small" {
		return 0, o.conclude(ctx, r, accepted, metav1.ConditionFalse, "TooLarge",
			"Only small environments are given out. Ask for a small one.")
	}
	return o.pace, o.conclude(ctx, r, accepted, metav1.ConditionTrue, "WithinLimits", "The environment is being made.")
}

// provide makes the environment: a namespace, and the requester's access to it. Each part may
// be there already, from an attempt that was cut short.
func (o *operator) provide(ctx context.Context, r *request) error {
	name := "env-" + r.Name
	ours, err := o.claim(ctx, name, r)
	if err != nil {
		return err
	}
	if !ours {
		return o.conclude(ctx, r, ready, metav1.ConditionFalse, "NameTaken",
			fmt.Sprintf("The namespace %s exists already, and is not this request's. Ask again under another name.", name))
	}
	_, err = o.cluster.RbacV1().RoleBindings(name).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: ownerRole},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: ownerRole},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: r.Spec.Requester}},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("letting the requester into %s: %w", name, err)
	}
	r.Status.Namespace = name
	return o.conclude(ctx, r, ready, metav1.ConditionTrue, "Created", "The environment is ready.")
}

// claim makes the namespace, marked as r's, and says whether it is r's: made now, or by an
// earlier attempt for the same request.
func (o *operator) claim(ctx context.Context, name string, r *request) (bool, error) {
	_, err := o.cluster.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{requestUID: string(r.UID)}},
	}, metav1.CreateOptions{})
	if err == nil {
		return true, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, fmt.Errorf("making %s: %w", name, err)
	}
	there, err := o.cluster.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", name, err)
	}
	return there.Annotations[requestUID] == string(r.UID), nil
}

// conclude writes one condition into r's status, and stores it.
func (o *operator) conclude(ctx context.Context, r *request, kind string, is metav1.ConditionStatus, reason, message string) error {
	meta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{
		Type: kind, Status: is, Reason: reason, Message: message,
		ObservedGeneration: r.Generation, LastTransitionTime: metav1.NewTime(o.now()),
	})
	if err := o.writeStatus(ctx, r); err != nil {
		return fmt.Errorf("storing %s: %w", reason, err)
	}
	return nil
}
