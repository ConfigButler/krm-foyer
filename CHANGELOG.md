# Changelog

## [0.7.0](https://github.com/ConfigButler/krm-foyer/compare/v0.6.0...v0.7.0) (2027-01-02)


### Features

* a login that any replica can finish ([#84](https://github.com/ConfigButler/krm-foyer/issues/84)) ([35ce34e](https://github.com/ConfigButler/krm-foyer/commit/35ce34ef0abcbacf2fc3b3e4a419a38a64f557c5))
* a logout that ends the session, copied cookies too ([#89](https://github.com/ConfigButler/krm-foyer/issues/89)) ([7b1370c](https://github.com/ConfigButler/krm-foyer/commit/7b1370cf77ed56c8c2ebc4bf8ee9a8098cc53db7))
* a logout that reaches every replica ([#85](https://github.com/ConfigButler/krm-foyer/issues/85)) ([55f9115](https://github.com/ConfigButler/krm-foyer/commit/55f9115c92a0d2eb9f4a86196f59b1558ae0ed7b))
* an Accept of the page's choice, a change to its own backend, and types for the browser helper ([#94](https://github.com/ConfigButler/krm-foyer/issues/94)) ([330665b](https://github.com/ConfigButler/krm-foyer/commit/330665be75f7f0f080e9a4f8bc5bca01e1a240f6))
* check what somebody has open as soon as their access changes ([#96](https://github.com/ConfigButler/krm-foyer/issues/96)) ([cc0540a](https://github.com/ConfigButler/krm-foyer/commit/cc0540afd7139ab6e29830d74b58ce768b82ad01))
* see where you are signed in, and sign out everywhere ([#99](https://github.com/ConfigButler/krm-foyer/issues/99)) ([b33ea27](https://github.com/ConfigButler/krm-foyer/commit/b33ea279c7570d234b28bb46e515d6e401ffe2d0))
* several replicas in the chart ([#86](https://github.com/ConfigButler/krm-foyer/issues/86)) ([6f5c08f](https://github.com/ConfigButler/krm-foyer/commit/6f5c08fc55ca670f09d1487f2824b2663d8737bc))
* signing out also ends the token at the API server ([#95](https://github.com/ConfigButler/krm-foyer/issues/95)) ([1a94548](https://github.com/ConfigButler/krm-foyer/commit/1a94548c9386b30f054aecfce24c535858be2a98))


### Bug Fixes

* a call to check now ends no shared stream at a very low rate ([#101](https://github.com/ConfigButler/krm-foyer/issues/101)) ([7b69642](https://github.com/ConfigButler/krm-foyer/commit/7b6964290daf1599ec1eff3bf9b6d0425b0e7b41))
* a rollout leaves no port that leads to a gone pod ([#93](https://github.com/ConfigButler/krm-foyer/issues/93)) ([f5218f6](https://github.com/ConfigButler/krm-foyer/commit/f5218f69529a31d13b6f33c0cddcf233f38a2765))
* collect garbage before the container's memory limit is reached ([#77](https://github.com/ConfigButler/krm-foyer/issues/77)) ([e826084](https://github.com/ConfigButler/krm-foyer/commit/e826084459b984858c3db637c31cf2871933ff7f))


### Documentation

* a plan for running several replicas ([#83](https://github.com/ConfigButler/krm-foyer/issues/83)) ([5621da4](https://github.com/ConfigButler/krm-foyer/commit/5621da4b8f70015e4955f82fd3f2c7cee51f4c93))
* what 90 rollouts and a lost pod measured, and two replicas recommended ([#103](https://github.com/ConfigButler/krm-foyer/issues/103)) ([1da7b84](https://github.com/ConfigButler/krm-foyer/commit/1da7b849ec1720c6254d341f594e667465c09bd2))
* what sessions need, and why they go in Valkey ([#88](https://github.com/ConfigButler/krm-foyer/issues/88)) ([8033655](https://github.com/ConfigButler/krm-foyer/commit/8033655201b661b99a87fda43b44755166de9196))


### Code Refactoring

* remove the notices between pods ([#92](https://github.com/ConfigButler/krm-foyer/issues/92)) ([f7a0f77](https://github.com/ConfigButler/krm-foyer/commit/f7a0f77d68d10f3d26cd0846b808e6e2389cc033))

## [0.6.0](https://github.com/ConfigButler/krm-foyer/compare/v0.5.0...v0.6.0) (2027-01-01)


### ⚠ BREAKING CHANGES

* tell a cluster's 401 from a session that ended, and test the oldest krm-stream library ([#72](https://github.com/ConfigButler/krm-foyer/issues/72))
* renew the certificate without a restart, and answer /auth/check behind Envoy ([#68](https://github.com/ConfigButler/krm-foyer/issues/68))
* check every open answer again ([#56](https://github.com/ConfigButler/krm-foyer/issues/56))

### Features

* a page that says what you may do ([#59](https://github.com/ConfigButler/krm-foyer/issues/59)) ([1bea2b8](https://github.com/ConfigButler/krm-foyer/commit/1bea2b8df4e775559c1626b2cc5dffddf4699c6e))
* a second example, answered by an operator, and an integration guide ([#61](https://github.com/ConfigButler/krm-foyer/issues/61)) ([b17e294](https://github.com/ConfigButler/krm-foyer/commit/b17e294dc7d02c8e144938cd6317a6ca484a212a))
* check every open answer again ([#56](https://github.com/ConfigButler/krm-foyer/issues/56)) ([316a589](https://github.com/ConfigButler/krm-foyer/commit/316a58978ed86b896b1949567eeb26af3a96e8d5))
* renew the certificate without a restart, and answer /auth/check behind Envoy ([#68](https://github.com/ConfigButler/krm-foyer/issues/68)) ([06c5841](https://github.com/ConfigButler/krm-foyer/commit/06c5841a0288e4467b137d2dcf514a28b6432c44))
* several clusters and a configurable API path ([#57](https://github.com/ConfigButler/krm-foyer/issues/57)) ([7c620bd](https://github.com/ConfigButler/krm-foyer/commit/7c620bd4c7ff4f1f47aab0071e4d23827a219fab))
* tell a cluster's 401 from a session that ended, and test the oldest krm-stream library ([#72](https://github.com/ConfigButler/krm-foyer/issues/72)) ([272801f](https://github.com/ConfigButler/krm-foyer/commit/272801f081b417d079f2e68e0cc3219a8be6abea))


### Bug Fixes

* build on krm-stream 0.12, and take a failed review for no answer ([#64](https://github.com/ConfigButler/krm-foyer/issues/64)) ([83c3028](https://github.com/ConfigButler/krm-foyer/commit/83c3028c4a28920fb5ea5138cb4c93d5f384b2f6))


### Documentation

* a guide to an existing Gateway, with every hop verified and tested ([#69](https://github.com/ConfigButler/krm-foyer/issues/69)) ([9e7bf9c](https://github.com/ConfigButler/krm-foyer/commit/9e7bf9c574238f81de257cdb6a7800a3cf1a6c06))
* create the namespace in the gateway guide, and leave no bait in the demo ([#74](https://github.com/ConfigButler/krm-foyer/issues/74)) ([091e102](https://github.com/ConfigButler/krm-foyer/commit/091e1025b4792fe1bc655b2f5f89520f8e4830de))
* design the next step: several clusters, and access checked while open ([#54](https://github.com/ConfigButler/krm-foyer/issues/54)) ([b5c1c97](https://github.com/ConfigButler/krm-foyer/commit/b5c1c975401258b14af9373289ad65368fd191ef))
* say what to do with each ingress, and run what the documents say ([#67](https://github.com/ConfigButler/krm-foyer/issues/67)) ([f4b1451](https://github.com/ConfigButler/krm-foyer/commit/f4b1451a4be5c1f3619fc2743b5f817ee1cf4a7c))

## [0.5.0](https://github.com/ConfigButler/krm-foyer/compare/v0.4.0...v0.5.0) (2026-12-24)


### Features

* pass a page's Audit-ID on to the API server ([#50](https://github.com/ConfigButler/krm-foyer/issues/50)) ([8ac93fe](https://github.com/ConfigButler/krm-foyer/commit/8ac93fe1a521e3d5f42cf2a154be4a7508ee447b))
* reach an API server at a path of its host ([#52](https://github.com/ConfigButler/krm-foyer/issues/52)) ([66595d3](https://github.com/ConfigButler/krm-foyer/commit/66595d3b9857a1fa0c535d1969e5de2122a62a3e))


### Bug Fixes

* **deps:** build on krm-stream 0.11 and client-go v0.37, with a full dependency and tooling round ([#49](https://github.com/ConfigButler/krm-foyer/issues/49)) ([905508c](https://github.com/ConfigButler/krm-foyer/commit/905508c125be8b2578914c3d1bbe3ce8ff974a5d))
* name the user in the log line of a refused Audit-ID ([#51](https://github.com/ConfigButler/krm-foyer/issues/51)) ([f4b2453](https://github.com/ConfigButler/krm-foyer/commit/f4b24536d8795e470355ad4c62e4b50bd0d5757c))

## [0.4.0](https://github.com/ConfigButler/krm-foyer/compare/v0.3.0...v0.4.0) (2026-10-29)


### Features

* share a resource in named namespaces alone ([#47](https://github.com/ConfigButler/krm-foyer/issues/47)) ([79f188e](https://github.com/ConfigButler/krm-foyer/commit/79f188ebf47388079971487c21bb1fa37e8ec147))

## [0.3.0](https://github.com/ConfigButler/krm-foyer/compare/v0.2.0...v0.3.0) (2026-10-06)


### Features

* answer an ingress's check, with identity for a domain backend ([#42](https://github.com/ConfigButler/krm-foyer/issues/42)) ([fae70b6](https://github.com/ConfigButler/krm-foyer/commit/fae70b68b0bb369ab9b74001788114181299119e))


### Bug Fixes

* **deps:** update krm-stream to 0.10.0 ([#45](https://github.com/ConfigButler/krm-foyer/issues/45)) ([3d4b8f0](https://github.com/ConfigButler/krm-foyer/commit/3d4b8f0c473a578a5a40bb50449c16ba07be7d89))


### Documentation

* list the chart on Artifact Hub with its repository ID and widget ([#41](https://github.com/ConfigButler/krm-foyer/issues/41)) ([6f4efff](https://github.com/ConfigButler/krm-foyer/commit/6f4efff9681b7a6870f69a5d8980ab7bf4bbff43))

## [0.2.0](https://github.com/ConfigButler/krm-foyer/compare/v0.1.0...v0.2.0) (2026-10-05)


### ⚠ BREAKING CHANGES

* -session-keys-file (chart: sessionKeys.secretName) is required, and -session-idle-timeout (bounds.sessionIdleTimeout) is removed. Everyone signs in again after the first upgrade; logout no longer revokes a copied session cookie.

### Features

* configure login parameters and expose Kubernetes identity ([#37](https://github.com/ConfigButler/krm-foyer/issues/37)) ([f98a49e](https://github.com/ConfigButler/krm-foyer/commit/f98a49ea6e7e53c2c1cee44e59dad73d8a1f8535))
* keep sessions in encrypted cookies across restarts ([#36](https://github.com/ConfigButler/krm-foyer/issues/36)) ([9a0731f](https://github.com/ConfigButler/krm-foyer/commit/9a0731f8877993d31b7ed0715ad9580dc597ca42))


### Bug Fixes

* sign and publish releases the way gitops-reverser does ([#39](https://github.com/ConfigButler/krm-foyer/issues/39)) ([56f24bd](https://github.com/ConfigButler/krm-foyer/commit/56f24bd7646f14e0716cfb48dee45d0ba969376e))

## 0.1.0 (2026-10-05)


### ⚠ BREAKING CHANGES

* krm_foyer_upstream_watches_open has an identity label (user or shared); a query on the bare name now sums both.

### Features

* a working demo: task demo, the hello example and the browser helper ([#17](https://github.com/ConfigButler/krm-foyer/issues/17)) ([8891215](https://github.com/ConfigButler/krm-foyer/commit/8891215b0c461b4a8436a927f4fa9ee1b26ab05d))
* bound requests and responses, end open watches with their session, and serve metrics ([#22](https://github.com/ConfigButler/krm-foyer/issues/22)) ([2a6f43c](https://github.com/ConfigButler/krm-foyer/commit/2a6f43c4033e5c77f338e3578685d44372e9a1cc))
* build streams on krm-stream 0.5.0, which maps the API server's answers and leaves retries to the browser ([#25](https://github.com/ConfigButler/krm-foyer/issues/25)) ([cdf1e23](https://github.com/ConfigButler/krm-foyer/commit/cdf1e23a6b1848287c768fca4a66354d209addc4))
* build streams on krm-stream 0.6.0, which refuses redirects and stops reopening early-ending watches ([#26](https://github.com/ConfigButler/krm-foyer/issues/26)) ([c746c0c](https://github.com/ConfigButler/krm-foyer/commit/c746c0c4358e79f7d8082539bc846830bc12d8f4))
* install krm-foyer with a Helm chart, which the e2e suite now installs through ([#30](https://github.com/ConfigButler/krm-foyer/issues/30)) ([9571a03](https://github.com/ConfigButler/krm-foyer/commit/9571a0390f2f1899052cfd9ce38a422bf3df2d6c))
* interruption pages for browser navigations ([#12](https://github.com/ConfigButler/krm-foyer/issues/12)) ([243da5c](https://github.com/ConfigButler/krm-foyer/commit/243da5c84c03e0f4e7add96cc30f316775e79667))
* live notes with krm-stream: user-authenticated streams, closed with their session ([#23](https://github.com/ConfigButler/krm-foyer/issues/23)) ([5bf5dfb](https://github.com/ConfigButler/krm-foyer/commit/5bf5dfb82223ca29f0aa865c66d6a1c3d7abb1db))
* OIDC login with PKCE, state and nonce, and /k8s behind sessions ([#11](https://github.com/ConfigButler/krm-foyer/issues/11)) ([a514dc8](https://github.com/ConfigButler/krm-foyer/commit/a514dc89783a2cf8ddaa5e0ddb6ffc9f0378b375))
* proxy /k8s with the user's token, path checking and upstream response rules ([#9](https://github.com/ConfigButler/krm-foyer/issues/9)) ([3355231](https://github.com/ConfigButler/krm-foyer/commit/3355231ce709824cb867a62dec428cd1b9bb4ffc))
* server-side sessions with CSRF and same-origin checks ([#10](https://github.com/ConfigButler/krm-foyer/issues/10)) ([047f10c](https://github.com/ConfigButler/krm-foyer/commit/047f10cf8ea3f2447d37137efa1d223d42f5b0ae))
* share one watch per scope among every user's streams, with the API server asked about each user ([#28](https://github.com/ConfigButler/krm-foyer/issues/28)) ([4b95da1](https://github.com/ConfigButler/krm-foyer/commit/4b95da11a9d90565494efca69f6feac4d561c5d8))
* upgrade krm-stream, enforce shared rate limits, and reconcile docs ([#31](https://github.com/ConfigButler/krm-foyer/issues/31)) ([50e79c6](https://github.com/ConfigButler/krm-foyer/commit/50e79c66c9e4550f8705535bda6c11abc1f807b4))


### Bug Fixes

* keep issuer error text out of the logs, compare e2e bodies, and keep sessions free of HTTP ([#16](https://github.com/ConfigButler/krm-foyer/issues/16)) ([da7efd8](https://github.com/ConfigButler/krm-foyer/commit/da7efd8cc92e0634f001355c60780c5f91d1e4bc))
* resend only krm-foyer's own CSRF refusals, log ID tokens by cause, and encrypt every hop of the demo ([#21](https://github.com/ConfigButler/krm-foyer/issues/21)) ([d7bd208](https://github.com/ConfigButler/krm-foyer/commit/d7bd208b61e8e7862d61e9d0e01d25d553e4b119))
* stop promptly with streams open, let concurrent logins finish, and harden the chart ([#34](https://github.com/ConfigButler/krm-foyer/issues/34)) ([15b3268](https://github.com/ConfigButler/krm-foyer/commit/15b32688ba78f68d17c5b36f393a9674017cd858))


### Documentation

* clarify live-resource architecture and frontend integrations ([#32](https://github.com/ConfigButler/krm-foyer/issues/32)) ([11c7ecd](https://github.com/ConfigButler/krm-foyer/commit/11c7ecdb6389d73413017a7ec883009157c0c3df))
* defer proxy subresources, qualify revocation, and specify decompression ([be2b463](https://github.com/ConfigButler/krm-foyer/commit/be2b46385cdbc17e90232929a949f6f70738de82))
* restructure around a vision and roadmap, and start without an allowlist ([#7](https://github.com/ConfigButler/krm-foyer/issues/7)) ([702aa65](https://github.com/ConfigButler/krm-foyer/commit/702aa657e4369a481035d616a02557778f12462d))
