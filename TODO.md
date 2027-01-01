# To do

## Move to Kubernetes 1.38

Checked on 2027-01-01. Waiting for k3s: it has only release candidates of 1.38
([releases](https://github.com/k3s-io/k3s/releases)), and the e2e suite runs on k3s.

krm-foyer already builds on client-go 0.38 with krm-stream 0.12, so no krm-stream release is needed.
krm-stream stays on 0.37 by choice, until controller-runtime is on 0.38.

**What to look out for.** client-go 0.38 decodes the events of a streaming-list watch concurrently
(`WatchListClientConcurrentDecoding`, on by default). That adds goroutines and a buffer of about 200
events to each watch. `TestAStalledPerUserStreamEndsWithItsAccess` failed on it 15 times out of 15.
With `KUBE_FEATURE_WatchListClientConcurrentDecoding=false`, all unit tests passed.

When k3s 1.38 is released, in a pull request of its own:

- [ ] Move `k8s.io/*` to 0.38 together (`kube-openapi` comes along), and kubectl and the k3s image to 1.38
- [ ] Find out why the test fails: the larger buffer may only upset how it detects a stalled stream,
      or a slow browser's stream may really end too early
- [ ] Run the rehearsal with the feature on and off, and compare memory and goroutines with 1800 streams
- [ ] Decide whether krm-foyer keeps the feature on, and write down why
- [ ] Correct the comment in `.github/dependabot.yml`: it says the Kubernetes minor has to wait for a
      krm-stream release
