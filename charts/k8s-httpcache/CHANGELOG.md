# Changelog

## [1.3.0](https://github.com/HBTGmbH/k8s-httpcache/compare/k8s-httpcache-v1.2.2...k8s-httpcache-v1.3.0) (2026-12-07)


### Features

* **sandbox:** confine the controller with Landlock and a seccomp filter once varnishd runs ([#106](https://github.com/HBTGmbH/k8s-httpcache/issues/106)) ([e4307e3](https://github.com/HBTGmbH/k8s-httpcache/commit/e4307e356aea0f6632a62e229acb86866b186931))
* **sandbox:** start varnishd under its own Landlock policy that denies the controller's credentials and allows executing only varnishd, the shell, rm and the C toolchain ([#107](https://github.com/HBTGmbH/k8s-httpcache/issues/107)) ([25f61e6](https://github.com/HBTGmbH/k8s-httpcache/commit/25f61e6231ab6d7224ae66a4f6cc5bcbf07978c4))

## [1.2.2](https://github.com/HBTGmbH/k8s-httpcache/compare/k8s-httpcache-v1.2.1...k8s-httpcache-v1.2.2) (2026-07-28)


### Bug Fixes

* correctness defects across the controller, chart and CI ([4830f00](https://github.com/HBTGmbH/k8s-httpcache/commit/4830f004afe0d3b3db616b0ac2779c7720111742))

## [1.2.1](https://github.com/HBTGmbH/k8s-httpcache/compare/k8s-httpcache-v1.2.0...k8s-httpcache-v1.2.1) (2026-07-15)


### Bug Fixes

* fail fast on monitors without metrics port, close VBE generation-scan blind spot ([b330412](https://github.com/HBTGmbH/k8s-httpcache/commit/b33041295802ff2a4bc266c0cb796eb67b10f2a3))
* issues across the controller, chart, and CI ([f0a7f9d](https://github.com/HBTGmbH/k8s-httpcache/commit/f0a7f9dcbffd6102d60e8ff6b2ae39c82cde0f93))
* race conditions and correctness issues ([7956b59](https://github.com/HBTGmbH/k8s-httpcache/commit/7956b59c7a736976f8109c9665cfa195b963020d))
* race in collectInitialState ([4f082f7](https://github.com/HBTGmbH/k8s-httpcache/commit/4f082f7928ebb10139052266cd9c6166df453244))
* re-generate Helm chart README and add linting step ([e534afa](https://github.com/HBTGmbH/k8s-httpcache/commit/e534afaecf85fe9bd5df65c2b9121896f3bfbbd9))
* values-map race, rollback-to-unproven-template, VBE series flapping, Inf buckets, fullnameOverride ([b3320b9](https://github.com/HBTGmbH/k8s-httpcache/commit/b3320b9ead5adc60bf366ed264d9930d89db7a0b))
* wire contract gates into CI, require HPA scaling target, close template-watch startup gap ([a572871](https://github.com/HBTGmbH/k8s-httpcache/commit/a572871d2d31638cfbf146e6dc9904203ef787ff))

## [1.2.0](https://github.com/HBTGmbH/k8s-httpcache/compare/k8s-httpcache-v1.1.0...k8s-httpcache-v1.2.0) (2026-06-27)


### Features

* **chart:** make most Helm values templateable ([5831319](https://github.com/HBTGmbH/k8s-httpcache/commit/5831319b2058fad235ed141556e6c2ad90f28b13))

## [1.1.0](https://github.com/HBTGmbH/k8s-httpcache/compare/k8s-httpcache-v1.0.0...k8s-httpcache-v1.1.0) (2026-06-20)


### Features

* **chart:** add additional optional resources to Helm chart ([01ad969](https://github.com/HBTGmbH/k8s-httpcache/commit/01ad969b9388c90e5f8277d011980af292670c37))
* **chart:** add more optional resources to Helm chart ([0b963fb](https://github.com/HBTGmbH/k8s-httpcache/commit/0b963fbf7c3a6b53d7eea6e9c51c1ef405a98f20))
* **chart:** add support for serving static files ([2db9f76](https://github.com/HBTGmbH/k8s-httpcache/commit/2db9f7650bc29d9ba6a81c927640c315edbe64ba))
* **chart:** enable frontend-sharding and drain by default ([bb48a9a](https://github.com/HBTGmbH/k8s-httpcache/commit/bb48a9a4b16a09034db0050e62cdbd751a8af7f7))
* **chart:** only compute VCL checksum annotation if not vcl.fileWatch ([b422cd9](https://github.com/HBTGmbH/k8s-httpcache/commit/b422cd9eb4403fa0d936f498e1205ec6faeb7b85))
* **chart:** support Helm templating within the VCL template ([f62310a](https://github.com/HBTGmbH/k8s-httpcache/commit/f62310afd4392c30416cf053ea27e2ae9ac12c1e))
* separate VCL watch from values dir watch ([915d323](https://github.com/HBTGmbH/k8s-httpcache/commit/915d323d22efd6bfb02e493bf0bc214e49a49bfb))


### Bug Fixes

* **chart:** use Helm value for HTTP metrics port ([17c440c](https://github.com/HBTGmbH/k8s-httpcache/commit/17c440cccbd5d49fb0fc884d9ad0e6909237adf0))

## 1.0.0 (2026-06-15)


### Features

* add dynamic backend discovery ([bd9f3f9](https://github.com/HBTGmbH/k8s-httpcache/commit/bd9f3f91af99d01f41cd047b0cbec8acea6cd09f))
* add Helm chart [skip ci] ([7571b3c](https://github.com/HBTGmbH/k8s-httpcache/commit/7571b3c992e8de1dc2aa3fd3c678887a8aa4fe36))
* add support for Vinyl Cache ([97e1d9a](https://github.com/HBTGmbH/k8s-httpcache/commit/97e1d9addaa72f3b2592cf39476d7a6ce0604f63))
* add TLS support for Varnish 9+ ([438be56](https://github.com/HBTGmbH/k8s-httpcache/commit/438be56585988631abad3e43d6c98fa9b24cdad4))
* make container ports configurable in Helm chart ([3b5795f](https://github.com/HBTGmbH/k8s-httpcache/commit/3b5795faad4c59c93a28159c0c4241a912cad1e0))
* rename .IP to .Host in frontend/backend VCL template model ([732f841](https://github.com/HBTGmbH/k8s-httpcache/commit/732f841ee8018ef62ebf0d171a5cefcec70230aa))
