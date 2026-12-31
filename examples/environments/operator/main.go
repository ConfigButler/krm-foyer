// Command operator answers EnvironmentRequests, the resource of the environments example. It is
// the domain's own controller, with its own service account: krm-foyer does not know it exists,
// and it does not know krm-foyer does. They meet in the resource.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

var requests = schema.GroupVersionResource{
	Group: "environments.krm-foyer.example", Version: "v1", Resource: "environmentrequests",
}

func main() {
	namespace := flag.String("namespace", "environments", "the namespace whose requests to answer")
	pace := flag.Duration("pace", 2*time.Second, "how long making an environment takes at least")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *namespace, *pace); err != nil {
		slog.Error("operator stopped", "error", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, namespace string, pace time.Duration) error {
	config, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cluster, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	resources, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	o := &operator{
		cluster: cluster, pace: pace, now: time.Now,
		writeStatus: func(ctx context.Context, r *request) error {
			u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
			if err != nil {
				return err
			}
			// It carries the version that was read, so a decision made on an old one is refused.
			_, err = resources.Resource(requests).Namespace(r.Namespace).
				UpdateStatus(ctx, &unstructured.Unstructured{Object: u}, metav1.UpdateOptions{})
			return err
		},
	}

	informer := dynamicinformer.NewFilteredDynamicInformer(resources, requests, namespace, 0, cache.Indexers{}, nil).Informer()
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	enqueue := func(obj any) {
		if key, err := cache.MetaNamespaceKeyFunc(obj); err == nil {
			queue.Add(key)
		}
	}
	// A deleted request needs nothing: its environment stays, as its requester's work is in it.
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: enqueue, UpdateFunc: func(_, obj any) { enqueue(obj) },
	}); err != nil {
		return err
	}
	go informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return errors.New("stopped before the requests were read")
	}
	slog.Info("answering requests", "namespace", namespace)
	context.AfterFunc(ctx, queue.ShutDown)
	for {
		key, shutdown := queue.Get()
		if shutdown {
			return nil
		}
		again, err := step(ctx, o, informer.GetStore(), key)
		switch {
		case err == nil:
			queue.Forget(key)
			if again > 0 {
				queue.AddAfter(key, again)
			}
		case apierrors.IsConflict(err), apierrors.IsNotFound(err):
			// Read too early, or deleted meanwhile. The cache is about to say which.
			queue.AddRateLimited(key)
		default:
			slog.Error("will try again", "request", key, "error", err)
			queue.AddRateLimited(key)
		}
		queue.Done(key)
	}
}

// step takes the request key names one step further, from what the cache has of it.
func step(ctx context.Context, o *operator, store cache.Store, key string) (time.Duration, error) {
	obj, there, err := store.GetByKey(key)
	if err != nil || !there {
		return 0, err
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return 0, fmt.Errorf("the cache holds a %T", obj)
	}
	r := &request{}
	// The conversion copies, so what the cache holds stays as it is.
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, r); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return o.reconcile(ctx, r)
}
