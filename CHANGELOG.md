# Changelog

## [0.11.0](https://github.com/nesty92/fleetci/compare/v0.10.1...v0.11.0) (2026-12-30)


### Features

* a merge queue for GitHub and GitLab ([#60](https://github.com/nesty92/fleetci/issues/60)) ([ea8a0bd](https://github.com/nesty92/fleetci/commit/ea8a0bdd4c725b9609e893171a9d24d35b872b9f))
* refuse jobs of pull requests from forks on public repos ([#61](https://github.com/nesty92/fleetci/issues/61)) ([776e691](https://github.com/nesty92/fleetci/commit/776e6917f0fa87259112ba8c67f30e08c4100d6d))
* test history, and pytest skips the tests a change can't affect ([#59](https://github.com/nesty92/fleetci/issues/59)) ([18375f1](https://github.com/nesty92/fleetci/commit/18375f1bb3208c269d69b7af28d6e7946648ac03))


### Bug Fixes

* a GitHub job on a fleet no longer crashes the controller ([#58](https://github.com/nesty92/fleetci/issues/58)) ([86376f7](https://github.com/nesty92/fleetci/commit/86376f785e86f763034a3c50de07212aaa0471bc))
* shutting down while a VM boots removes the VMs ([#56](https://github.com/nesty92/fleetci/issues/56)) ([8b781d5](https://github.com/nesty92/fleetci/commit/8b781d573f846f33f7c179ad388c57ca16b00516))

## [0.10.1](https://github.com/nesty92/fleetci/compare/v0.10.0...v0.10.1) (2026-12-17)


### Bug Fixes

* **deps:** fleetingd v0.4.0-fleetci.5, with the host's kernel requirements ([#55](https://github.com/nesty92/fleetci/issues/55)) ([a516124](https://github.com/nesty92/fleetci/commit/a51612474b78df74bef938f5203b647aaf52cbcc))
* **deps:** x/crypto 0.59.0 for dials that hang on a dropped ssh connection ([#52](https://github.com/nesty92/fleetci/issues/52)) ([e9c98b6](https://github.com/nesty92/fleetci/commit/e9c98b66c776e80fc35d8374828115d37e9872ee))

## [0.10.0](https://github.com/nesty92/fleetci/compare/v0.9.1...v0.10.0) (2026-11-18)


### Features

* class metrics in serve and plugin modes ([#50](https://github.com/nesty92/fleetci/issues/50)) ([24e86bd](https://github.com/nesty92/fleetci/commit/24e86bdb1c9fc606086bc6e99ae880d00b59f0e8))

## [0.9.1](https://github.com/nesty92/fleetci/compare/v0.9.0...v0.9.1) (2026-11-16)


### Bug Fixes

* parallel restores of one cache entry, and a reclaim watch stuck on a dropped connection ([#48](https://github.com/nesty92/fleetci/issues/48)) ([64c05da](https://github.com/nesty92/fleetci/commit/64c05da4555af43eda5411616d13e2e9294f9b44))

## [0.9.0](https://github.com/nesty92/fleetci/compare/v0.8.0...v0.9.0) (2026-11-16)


### Features

* shell into a failed job's VM ([#44](https://github.com/nesty92/fleetci/issues/44)) ([bbb13ae](https://github.com/nesty92/fleetci/commit/bbb13aeb1ee6d62dcad9cb07c74468f5eb6026bb))
* **usage:** keep job usage in SQLite ([#47](https://github.com/nesty92/fleetci/issues/47)) ([9aa05cf](https://github.com/nesty92/fleetci/commit/9aa05cf0c19021d565c3f9ecc72550e67031ce66))


### Bug Fixes

* **fleet:** ask a silent metadata service less often instead of giving up on it ([#46](https://github.com/nesty92/fleetci/issues/46)) ([c6b4725](https://github.com/nesty92/fleetci/commit/c6b4725de172b5aa7026396ed792aab55148fde1))

## [0.8.0](https://github.com/nesty92/fleetci/compare/v0.7.0...v0.8.0) (2026-11-16)


### Features

* a cache disk for each job, in front of GitLab's cache and actions/cache ([#40](https://github.com/nesty92/fleetci/issues/40)) ([7f3a435](https://github.com/nesty92/fleetci/commit/7f3a43540bc091a892ed91d8575fb1d9be4a7de1))
* **cache:** keep a big project's checkout on its cache disk ([#42](https://github.com/nesty92/fleetci/issues/42)) ([e5b6959](https://github.com/nesty92/fleetci/commit/e5b69593400209ab2f91a842cc3640f9f22f5bd6))
* **usage:** say whether each job's class is too small, too big or outgrown ([#39](https://github.com/nesty92/fleetci/issues/39)) ([4c3ee9b](https://github.com/nesty92/fleetci/commit/4c3ee9b6dd18d9b9669e23c8691040ffb4029f31))


### Bug Fixes

* **release:** find the binaries through GoReleaser's artifacts.json ([#33](https://github.com/nesty92/fleetci/issues/33)) ([fcff245](https://github.com/nesty92/fleetci/commit/fcff24533aff4a3d3a303819fff1cacb9450415c))

## [0.7.0](https://github.com/nesty92/fleetci/compare/v0.6.0...v0.7.0) (2026-11-10)


### Features

* a fleet of machines run from controllers ([#31](https://github.com/nesty92/fleetci/issues/31)) ([8503255](https://github.com/nesty92/fleetci/commit/85032553f9e86429353f5f403ef950547e0893ca))
* a restart of fleetci serve keeps the GitHub jobs running on its VMs ([#30](https://github.com/nesty92/fleetci/issues/30)) ([275b04f](https://github.com/nesty92/fleetci/commit/275b04f9c267493d5ddcf292bcf8614fd9592e6e))
* **github:** serve whole orgs, sign in as a GitHub App, and start jobs from webhooks ([#25](https://github.com/nesty92/fleetci/issues/25)) ([6ac3617](https://github.com/nesty92/fleetci/commit/6ac3617e5bef0d4cbe0cae3ac3c23bfe238b0b91)), closes [#12](https://github.com/nesty92/fleetci/issues/12) [#13](https://github.com/nesty92/fleetci/issues/13)
* **images:** a small VM image for fleetingd, built and published by CI ([#27](https://github.com/nesty92/fleetci/issues/27)) ([5b40b46](https://github.com/nesty92/fleetci/commit/5b40b460f6efa66ab71adac4b7db19a8ecc9f70d))
* run workflows written for GitHub's hosted runners unchanged ([#29](https://github.com/nesty92/fleetci/issues/29)) ([a079b47](https://github.com/nesty92/fleetci/commit/a079b472d7b97b9b42b86465920abb183a8c00d0))


### Performance Improvements

* a waiting job gets its runner in about 1 s instead of 6 ([#28](https://github.com/nesty92/fleetci/issues/28)) ([911ea05](https://github.com/nesty92/fleetci/commit/911ea057d247770cdab2066761eac83e7cfca7dd))

## [0.6.0](https://github.com/nesty92/fleetci/compare/v0.5.0...v0.6.0) (2026-11-07)


### Features

* **fleet:** stop placing jobs on a VM with a spot interruption notice ([91a4888](https://github.com/nesty92/fleetci/commit/91a4888d01ac956fa38b5122b25b64afee7069d4))
* **gitlab:** run a gitlab-runner config.toml's runners embedded ([1d4fe59](https://github.com/nesty92/fleetci/commit/1d4fe59b5edc20f2c2aa961a52cdf4d604674e09))
* **gitlab:** run GitLab jobs in fleetci's own process ([8a9bc79](https://github.com/nesty92/fleetci/commit/8a9bc79199cb9cfbf47235cd20240dacd669fe0c))
* **source:** put job sources behind an interface, as fleeting's providers are ([ccff76e](https://github.com/nesty92/fleetci/commit/ccff76e929af5c3e365e4bfb77ab320ea388c426))


### Bug Fixes

* **fleet:** skip hosts the plugin reports unhealthy before placing a job ([22ad22c](https://github.com/nesty92/fleetci/commit/22ad22c9bcf87eeaea13a06d2a14c0841ad8a8cb)), closes [#6](https://github.com/nesty92/fleetci/issues/6)
* **github:** wait out rate limits, remove orphaned runners, serve a job whose runner took another ([3978e55](https://github.com/nesty92/fleetci/commit/3978e5522fccd381af399c26399cf8d19575a597))
* **proxy:** bound the ssh handshake, and fuzz the shared connection under network faults ([1bd9d22](https://github.com/nesty92/fleetci/commit/1bd9d226cb94151c5831e792a4283c368f902a34))
* **reclaim:** keep watching a host through IMDS throttling, errors and resets ([9726948](https://github.com/nesty92/fleetci/commit/9726948721931e64acc4fbe7f23ea4592f56909e))

## [0.5.0](https://github.com/nesty92/fleetci/compare/v0.4.0...v0.5.0) (2026-11-06)


### Features

* **fleet:** classes on this machine share its CPUs and memory ([63b476f](https://github.com/nesty92/fleetci/commit/63b476f70d0f12db8d398258f40b4623f05dddaa))
* **fleet:** nominate a job that waited 10 minutes to its host ([e5f2820](https://github.com/nesty92/fleetci/commit/e5f2820528327eb2766f83adb0a768338dd739dc))
* **fleet:** place a class's jobs across its hosts, packing by default ([19a879c](https://github.com/nesty92/fleetci/commit/19a879cc1c6ebf7e1b740af5cdff68d75388e964))

## [0.4.0](https://github.com/nesty92/fleetci/compare/v0.3.0...v0.4.0) (2026-11-05)


### Features

* **fleet:** overflow sends a full class's jobs to another class ([77995aa](https://github.com/nesty92/fleetci/commit/77995aa3d6db0318f383d3503f00d31e93d652b8))
* **fleet:** reuse VMs per class for GitLab ([f0dba0e](https://github.com/nesty92/fleetci/commit/f0dba0e7c91c819ebcb68d778ceb45a32c29c9de))

## [0.3.0](https://github.com/nesty92/fleetci/compare/v0.2.0...v0.3.0) (2026-11-05)


### Features

* fleetci serve runs GitHub jobs without gitlab-runner ([f1599f9](https://github.com/nesty92/fleetci/commit/f1599f9aab572102f16d409ea932aef44bef98cb))
* fleetci watchdog restarts gitlab-runner when its plugin is gone ([bb3aea3](https://github.com/nesty92/fleetci/commit/bb3aea31e12cd568f51fd1958573bad66fa5c50c))
* **github:** cache_url sends Actions caches to a self-hosted cache server ([8b3248d](https://github.com/nesty92/fleetci/commit/8b3248dd620ce8cf043d968daf910caeebd514ec))
* **hack:** cold boot timings, Cloud Hypervisor against Firecracker ([d3a9b3d](https://github.com/nesty92/fleetci/commit/d3a9b3d02fd6be497a94a4d8f16252a1ace71dbe))
* **hack:** Firecracker run of the m1 snapshot experiment ([c456413](https://github.com/nesty92/fleetci/commit/c456413adca88844cbdff946465a3da453e2de15))
* **hack:** Firecracker with Ubuntu's kernel in the snapshot experiment ([8ff520e](https://github.com/nesty92/fleetci/commit/8ff520e959f074be8d6239d44d335be21527efde))
* **hack:** local Actions cache server on RustFS, zstd and a slimmer m1 image ([41a6b1d](https://github.com/nesty92/fleetci/commit/41a6b1d1f5231ebdd659d4b865162509ac25e5ab))
* **hack:** m1 builds fleetingd from our fork and can run 1vcpu-2gb on it too ([3e0c632](https://github.com/nesty92/fleetci/commit/3e0c6322180f4c3d683a394261c6307157d617cb))
* **hack:** m1 kit with a Cloud Hypervisor microVM class through fleetingd ([15b9190](https://github.com/nesty92/fleetci/commit/15b919085d5935911ea0e4c33ed4186aa5521791))
* **hack:** m1's fleetingd groups share one image and build it at start ([eba1871](https://github.com/nesty92/fleetci/commit/eba1871150bfa1862fe6a32990107dcd32558759))
* **hack:** reflink disks and a quiet console for the Firecracker runs ([5a745b2](https://github.com/nesty92/fleetci/commit/5a745b29d9074bf8c62ac740503092b2a1a879f4))
* **hack:** snapshot and restore experiment for the m1 microVMs ([06c8377](https://github.com/nesty92/fleetci/commit/06c8377cdef0f6c55826054b4370b0a7e7a33cdb))
* **hack:** snapshot clones re-addressed by a vsock agent, in fleetingd's network model ([df61a17](https://github.com/nesty92/fleetci/commit/df61a176b7884da3118c197a4b3a0798b73df416))
* public GitLab CI template with a standard class ladder ([e7c8cb9](https://github.com/nesty92/fleetci/commit/e7c8cb9d56078103b90a25362a8c52701370fd64))


### Bug Fixes

* **fleet:** start a class's plugin again when it dies ([16d4289](https://github.com/nesty92/fleetci/commit/16d428977992116eb1a14e1a4189846f3e63976a))
* **github:** log the job a runner took, not only the one it was for ([e4dbe82](https://github.com/nesty92/fleetci/commit/e4dbe821c8eaed5717260a47314f54a0ec007377))
* notice a vanished VM in seconds, not when TCP gives up ([1a88de5](https://github.com/nesty92/fleetci/commit/1a88de5ada21926924a5738028ae5fe12d791900))


### Performance Improvements

* **fleet:** look for new instances every second and retry SSH sooner ([0a9b189](https://github.com/nesty92/fleetci/commit/0a9b189e93723d6db50fa1d5b51abdeb1915ff21))

## [0.2.0](https://github.com/nesty92/fleetci/compare/v0.1.0...v0.2.0) (2026-11-04)


### Features

* fleetci ci-include, and install steps from nothing to a first job ([4065de9](https://github.com/nesty92/fleetci/commit/4065de9b2510b1cc00d825887cfbc5906f37f220))

## 0.1.0 (2026-11-04)


### Features

* publish releases with binaries and checksums ([d52e64c](https://github.com/nesty92/fleetci/commit/d52e64c07e23351ec733825e092e44e83f9a3754))


### Continuous Integration

* use the maintained release-please action ([de28d42](https://github.com/nesty92/fleetci/commit/de28d429d9aa12792346b7eabb6b0375b3268ab7))
