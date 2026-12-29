# Changelog

## [0.46.1](https://github.com/wilke/GoWe/compare/v0.46.0...v0.46.1) (2026-12-28)


### Bug Fixes

* workers keep reporting a finished task while the server is away ([#462](https://github.com/wilke/GoWe/issues/462)) ([c57b252](https://github.com/wilke/GoWe/commit/c57b2525bf968ad71c29d78ad99f330cfdbbb2a3))

## [0.46.0](https://github.com/wilke/GoWe/compare/v0.45.1...v0.46.0) (2026-12-28)


### Features

* pause the worker queue and stop submissions for rollouts ([#460](https://github.com/wilke/GoWe/issues/460)) ([410e5e7](https://github.com/wilke/GoWe/commit/410e5e7283d62e0688ef9105e50acec4f6ccf547))

## [0.45.1](https://github.com/wilke/GoWe/compare/v0.45.0...v0.45.1) (2026-12-22)


### Bug Fixes

* service identities use open worker groups like signed-in users ([#454](https://github.com/wilke/GoWe/issues/454)) ([68b5a83](https://github.com/wilke/GoWe/commit/68b5a838657c77d72844f416702aea78e430804a))

## [0.45.0](https://github.com/wilke/GoWe/compare/v0.44.0...v0.45.0) (2026-12-22)


### Features

* gpu_placement hint lets a shared service prefer an empty GPU ([#450](https://github.com/wilke/GoWe/issues/450)) ([#451](https://github.com/wilke/GoWe/issues/451)) ([b6d029f](https://github.com/wilke/GoWe/commit/b6d029fd1d36c432fafb810dd95865e3cf75b9bf))
* worker labels, required labels and exclusive workers ([#448](https://github.com/wilke/GoWe/issues/448)) ([23998f4](https://github.com/wilke/GoWe/commit/23998f44fb3d6170b180f1834de35b04cc18b5a5))


### Bug Fixes

* log queued-task stuck warnings once per 10 minutes and tell waiting from not picked up ([#452](https://github.com/wilke/GoWe/issues/452)) ([a317ac9](https://github.com/wilke/GoWe/commit/a317ac9b418e3a9307da45289d0429bcd4545784))
* service identities use only worker groups that list them, cannot replace workflows or take another owner's name ([#453](https://github.com/wilke/GoWe/issues/453)) ([0c8c311](https://github.com/wilke/GoWe/commit/0c8c311e57a531cd4af46b7bf0e0e1f14b9312fa))

## [0.44.0](https://github.com/wilke/GoWe/compare/v0.43.0...v0.44.0) (2026-12-21)


### Features

* guards and routing for datasets fetched from Shock ([#442](https://github.com/wilke/GoWe/issues/442)) ([1ac82ed](https://github.com/wilke/GoWe/commit/1ac82edd445139922f78c70d96695e79ac34387d))
* storage credential of a service identity's service for fetched datasets ([#445](https://github.com/wilke/GoWe/issues/445)) ([d0e9563](https://github.com/wilke/GoWe/commit/d0e9563230f84f9d07cef04a1a3f6ac8d276266a))
* worker fetches and mounts SquashFS datasets from Shock ([#444](https://github.com/wilke/GoWe/issues/444)) ([f089425](https://github.com/wilke/GoWe/commit/f089425313c89c7cf1105121cc068258c4c12c88))

## [0.43.0](https://github.com/wilke/GoWe/compare/v0.42.0...v0.43.0) (2026-12-20)


### Features

* Shock credential of a service identity's service for its container image ([#440](https://github.com/wilke/GoWe/issues/440)) ([96127a6](https://github.com/wilke/GoWe/commit/96127a61e6e00666207791f52357f06dc3860ec0)), closes [#433](https://github.com/wilke/GoWe/issues/433)

## [0.42.0](https://github.com/wilke/GoWe/compare/v0.41.0...v0.42.0) (2026-12-20)


### Features

* guards and routing for container images stored in Shock ([#435](https://github.com/wilke/GoWe/issues/435)) ([6c23912](https://github.com/wilke/GoWe/commit/6c239125559125e1a30bf454de0ae60cae351ae6)), closes [#433](https://github.com/wilke/GoWe/issues/433)
* worker artifact cache and fetch for container images stored in Shock ([#438](https://github.com/wilke/GoWe/issues/438)) ([16c2e9f](https://github.com/wilke/GoWe/commit/16c2e9fb8292ea8931ae4fd77d6ed1ef2fa2d7e4)), closes [#433](https://github.com/wilke/GoWe/issues/433)

## [0.41.0](https://github.com/wilke/GoWe/compare/v0.40.2...v0.41.0) (2026-12-15)


### Features

* queue order by submission with admin priority; worker, server and UI hardening ([#431](https://github.com/wilke/GoWe/issues/431)) ([b4e71a1](https://github.com/wilke/GoWe/commit/b4e71a1deadbb39f5d0f1122a04b2580107d2cc1)), closes [#419](https://github.com/wilke/GoWe/issues/419)


### Bug Fixes

* refuse cyclic or over-deep expression results ([#428](https://github.com/wilke/GoWe/issues/428)) ([45b0b11](https://github.com/wilke/GoWe/commit/45b0b11f812296281540bc69b98bd48901a76825))


### Security

* read only files the server staged on behalf of a submission ([#430](https://github.com/wilke/GoWe/issues/430)) ([b17d54f](https://github.com/wilke/GoWe/commit/b17d54fbda33e2034393987530e3460c37d1b29a))

## [0.40.2](https://github.com/wilke/GoWe/compare/v0.40.1...v0.40.2) (2026-12-14)


### Security

* confine InitialWorkDirRequirement entries and container arguments ([#426](https://github.com/wilke/GoWe/issues/426)) ([54890ad](https://github.com/wilke/GoWe/commit/54890addb36ca18868b2018484ae06b3d31bb007))
* confine stage-in to the task directory ([#424](https://github.com/wilke/GoWe/issues/424)) ([81536c2](https://github.com/wilke/GoWe/commit/81536c2b1ba992c135e3e262d28b95e6f61537f3))
* write expression outputs only inside their output directory ([#427](https://github.com/wilke/GoWe/issues/427)) ([881798a](https://github.com/wilke/GoWe/commit/881798a12ece4c47f0fc4c96cebeccfd8d17b391))

## [0.40.1](https://github.com/wilke/GoWe/compare/v0.40.0...v0.40.1) (2026-12-13)


### Security

* restrict server-host executors to admins ([#422](https://github.com/wilke/GoWe/issues/422)) ([6b22f89](https://github.com/wilke/GoWe/commit/6b22f89ba4a15400269f022b67321002310dddb6))

## [0.40.0](https://github.com/wilke/GoWe/compare/v0.39.0...v0.40.0) (2026-12-12)


### Features

* **ui:** tasks page for all users with per-viewer visibility ([#420](https://github.com/wilke/GoWe/issues/420)) ([5454bb3](https://github.com/wilke/GoWe/commit/5454bb3c32d164b3277d9d99c04614beee31f255))

## [0.39.0](https://github.com/wilke/GoWe/compare/v0.38.0...v0.39.0) (2026-12-11)


### Features

* service follow-ups (wait reason, share in lists, image check, adopted state) ([#416](https://github.com/wilke/GoWe/issues/416)) ([3f78dfb](https://github.com/wilke/GoWe/commit/3f78dfb9743a94f9c297408eddd787934fecf522))

## [0.38.0](https://github.com/wilke/GoWe/compare/v0.37.0...v0.38.0) (2026-12-11)


### Features

* gpu_memory hint and fraction input for services ([#411](https://github.com/wilke/GoWe/issues/411)) ([6e10058](https://github.com/wilke/GoWe/commit/6e100581fa77454502dfc1a14d55303271e993e9))
* **server:** place services on shared GPUs by declared memory ([#413](https://github.com/wilke/GoWe/issues/413)) ([1250114](https://github.com/wilke/GoWe/commit/1250114d89eaef4203a20c91e5a4a8ad92d84745))
* **worker:** --gpu-share, services share a GPU by declared memory ([#414](https://github.com/wilke/GoWe/issues/414)) ([7d4d2ea](https://github.com/wilke/GoWe/commit/7d4d2ea0e9332b420eb8d7a42c71e937eafd48c0))

## [0.37.0](https://github.com/wilke/GoWe/compare/v0.36.0...v0.37.0) (2026-12-11)


### Features

* services list (REST, UI tab, CLI) ([#409](https://github.com/wilke/GoWe/issues/409)) ([9238b62](https://github.com/wilke/GoWe/commit/9238b62976a06206b0ba6f504537e150dc108d59))

## [0.36.0](https://github.com/wilke/GoWe/compare/v0.35.0...v0.36.0) (2026-12-09)


### Features

* storage credential for Shock staging by service identities ([#406](https://github.com/wilke/GoWe/issues/406)) ([1dbc4f1](https://github.com/wilke/GoWe/commit/1dbc4f1974bc553268cf7e9c4ecce143ed857473))
* **worker:** Shock staging with the job's credential ([#405](https://github.com/wilke/GoWe/issues/405)) ([e40cd27](https://github.com/wilke/GoWe/commit/e40cd2767e2c45736b74ab1780e3a7c92dde711f))


### Security

* **worker:** the staging token is sent over http(s) only to listed hosts ([#403](https://github.com/wilke/GoWe/issues/403)) ([413a3e9](https://github.com/wilke/GoWe/commit/413a3e989ce4be6b801dbf5e49fc45640063a94d))

## [0.35.0](https://github.com/wilke/GoWe/compare/v0.34.0...v0.35.0) (2026-12-08)


### Features

* **server:** a service-mode worker takes its row up again after a restart ([#400](https://github.com/wilke/GoWe/issues/400)) ([996f858](https://github.com/wilke/GoWe/commit/996f8581847ec46a19ab5b0d53d2f7151124ef6a))
* **worker:** --keep-services keeps services running across a worker restart ([#402](https://github.com/wilke/GoWe/issues/402)) ([4f91b1b](https://github.com/wilke/GoWe/commit/4f91b1b728eee155a1b749e2090c95340bf3900c))

## [0.34.0](https://github.com/wilke/GoWe/compare/v0.33.0...v0.34.0) (2026-11-27)


### Features

* **server:** a service task is never started a second time ([#396](https://github.com/wilke/GoWe/issues/396)) ([4d6acda](https://github.com/wilke/GoWe/commit/4d6acdada3be04451226c06b9d9f78c35a6c675a))
* **server:** gowe:Service hint and registration rule for service workflows ([#393](https://github.com/wilke/GoWe/issues/393)) ([ab20903](https://github.com/wilke/GoWe/commit/ab209033b516d66df09dff9cd2c69462697236ca))
* **server:** stopping a service keeps its GPUs until the worker confirms ([#397](https://github.com/wilke/GoWe/issues/397)) ([08b7b0e](https://github.com/wilke/GoWe/commit/08b7b0ebea2e3f3c24d4f85124ae591418a3ae41))
* **server:** workers report a status for each running service ([#398](https://github.com/wilke/GoWe/issues/398)) ([dfd7a7e](https://github.com/wilke/GoWe/commit/dfd7a7e3f78b2db85043a443eb725d535129d2d9))
* **worker:** --service-mode runs long-lived model servers ([#399](https://github.com/wilke/GoWe/issues/399)) ([fd0c2c0](https://github.com/wilke/GoWe/commit/fd0c2c069e4c630c80d2d9f7a0ec5536a6841539))


### Bug Fixes

* **ui:** only the owner or an admin deletes a workflow in the web UI ([#395](https://github.com/wilke/GoWe/issues/395)) ([658baee](https://github.com/wilke/GoWe/commit/658baee6dac54a76514c4395ec89af8016c8e750))

## [0.33.0](https://github.com/wilke/GoWe/compare/v0.32.0...v0.33.0) (2026-11-26)


### Features

* **server:** service tokens for programs, and three access fixes found on the way ([#391](https://github.com/wilke/GoWe/issues/391)) ([1750b4c](https://github.com/wilke/GoWe/commit/1750b4c326bae93ca9d4e98e0d336b9af13d1da5))

## [0.32.0](https://github.com/wilke/GoWe/compare/v0.31.0...v0.32.0) (2026-11-26)


### Features

* **server:** keep a history of a task's earlier attempts ([#389](https://github.com/wilke/GoWe/issues/389)) ([fc7c0af](https://github.com/wilke/GoWe/commit/fc7c0afcc86b825c9512d7a43d5334866d8ed0bd))
* **worker:** remove kept task directories after --kept-task-dir-ttl ([#390](https://github.com/wilke/GoWe/issues/390)) ([243bf7d](https://github.com/wilke/GoWe/commit/243bf7df2552e5bc1e365ab73acf9e5dc2926636))


### Bug Fixes

* **worker:** start a rerun task in a fresh directory and keep the earlier attempt's ([#387](https://github.com/wilke/GoWe/issues/387)) ([38cf4a8](https://github.com/wilke/GoWe/commit/38cf4a8b5a8f8595f12a77fb794175cad9aa2a82))

## [0.31.0](https://github.com/wilke/GoWe/compare/v0.30.0...v0.31.0) (2026-11-26)


### Features

* **server:** manager worker list, safe worker removal, worker peer address ([#385](https://github.com/wilke/GoWe/issues/385)) ([4f0095d](https://github.com/wilke/GoWe/commit/4f0095df14417a17e6c3137a949bff70dde59f9e))
* **server:** restrict which submitters may target a worker group ([#382](https://github.com/wilke/GoWe/issues/382)) ([1c8f013](https://github.com/wilke/GoWe/commit/1c8f01364c0a9c4faf564be29ef3a97b6549393d))
* **server:** store the worker group policy in the database ([#383](https://github.com/wilke/GoWe/issues/383)) ([96a4ca5](https://github.com/wilke/GoWe/commit/96a4ca593414713cad9514ab28a32f8756367276))
* **server:** worker group managers for users and group keys ([#384](https://github.com/wilke/GoWe/issues/384)) ([14a60d8](https://github.com/wilke/GoWe/commit/14a60d81effc5002a05e450580df63447c9d9403))
* **ui:** worker group pages for admins and group managers ([#386](https://github.com/wilke/GoWe/issues/386)) ([40c4934](https://github.com/wilke/GoWe/commit/40c4934951e8205920faf43d40534c185b7ee5bc))


### Bug Fixes

* **ui:** let wide tables scroll instead of clipping them ([#380](https://github.com/wilke/GoWe/issues/380)) ([4a7e33e](https://github.com/wilke/GoWe/commit/4a7e33e3cdc60224b9f7711a519de5f604a5bf28))

## [0.30.0](https://github.com/wilke/GoWe/compare/v0.29.0...v0.30.0) (2026-11-25)


### Features

* copy tool from SQLite to PostgreSQL ([#379](https://github.com/wilke/GoWe/issues/379)) ([103eba5](https://github.com/wilke/GoWe/commit/103eba548b1398110d1f57556d96efd07f73d20f))
* **server:** select PostgreSQL with --db postgres:// ([#378](https://github.com/wilke/GoWe/issues/378)) ([246733e](https://github.com/wilke/GoWe/commit/246733e2af6dfa804958ca780c60827b9e4eb7be))
* **store:** PostgreSQL backend ([#377](https://github.com/wilke/GoWe/issues/377)) ([6e04531](https://github.com/wilke/GoWe/commit/6e04531fab9e900a9ac5e44ef181255d7a584218))


### Bug Fixes

* **store:** write timestamps as fixed-width UTC ([#373](https://github.com/wilke/GoWe/issues/373)) ([0251be1](https://github.com/wilke/GoWe/commit/0251be1bf07be2f7bf52ab8407a3ac771d06a33f))

## [0.29.0](https://github.com/wilke/GoWe/compare/v0.28.1...v0.29.0) (2026-11-25)


### Features

* **cwl/apps:** port IWC generic viral variant calling and consensus ([#345](https://github.com/wilke/GoWe/issues/345)) ([7d2af81](https://github.com/wilke/GoWe/commit/7d2af8137a854e51986c96f372a5b6db402ad381))
* **cwl/apps:** port IWC SARS-CoV-2 WGS paired-end variant calling ([#344](https://github.com/wilke/GoWe/issues/344)) ([799ee3c](https://github.com/wilke/GoWe/commit/799ee3c0649037358ca9c03b5ef45756e937fa8b))
* GPU count per task and per-task GPU assignment ([#372](https://github.com/wilke/GoWe/issues/372)) ([a29daf6](https://github.com/wilke/GoWe/commit/a29daf6bd2b6a666b63462ccedb06212cf46cc04))
* **server:** charge resources at checkout and gate on free worker and host capacity ([#366](https://github.com/wilke/GoWe/issues/366)) ([0620791](https://github.com/wilke/GoWe/commit/0620791265c5ab125692ab2a942e97003d7e21ae))
* **server:** hold later tasks for a large task waiting on a worker's capacity ([#371](https://github.com/wilke/GoWe/issues/371)) ([7834b18](https://github.com/wilke/GoWe/commit/7834b18fa80a457bc68aca2670545491b013b96e))
* **server:** per-host view (GET /api/v1/hosts and fleet page) ([#365](https://github.com/wilke/GoWe/issues/365)) ([ed15b0b](https://github.com/wilke/GoWe/commit/ed15b0bdadcaa7fa4860a3cffcbde6504f4becc4)), closes [#323](https://github.com/wilke/GoWe/issues/323)
* **worker:** host and GPU usage in heartbeats, per-host metrics ([#364](https://github.com/wilke/GoWe/issues/364)) ([100161d](https://github.com/wilke/GoWe/commit/100161d334804a25073c678cd34754db0ac9f495)), closes [#323](https://github.com/wilke/GoWe/issues/323)
* **worker:** report host identity, capacity and GPU inventory at registration ([#363](https://github.com/wilke/GoWe/issues/363)) ([e1223c6](https://github.com/wilke/GoWe/commit/e1223c6fe50d7d28f1664d1b29a53ae13bed33e2)), closes [#323](https://github.com/wilke/GoWe/issues/323)
* **worker:** run several tasks at once with --concurrency ([#370](https://github.com/wilke/GoWe/issues/370)) ([13096e9](https://github.com/wilke/GoWe/commit/13096e9d6fe1f6134d288ddb2b51c0fa160dbf84))


### Bug Fixes

* **scripts:** exit non-zero when conformance tests fail ([#354](https://github.com/wilke/GoWe/issues/354)) ([3e9e68b](https://github.com/wilke/GoWe/commit/3e9e68b5e4da53dd312b20c0f0dfb1878cc9c800))
* **server:** stop assuming one task per worker in complete and reaper ([#367](https://github.com/wilke/GoWe/issues/367)) ([1808258](https://github.com/wilke/GoWe/commit/1808258752758f4272990a5aaa1d4dcae9858ca2))
* **store:** requeue a worker's running tasks when it is deleted ([#360](https://github.com/wilke/GoWe/issues/360)) ([42f6e5c](https://github.com/wilke/GoWe/commit/42f6e5cdbdc0f18a9605a7a20d6f10ae05c54d45)), closes [#358](https://github.com/wilke/GoWe/issues/358)
* **toolexec:** signal the whole process group on cancel ([#359](https://github.com/wilke/GoWe/issues/359)) ([0f68885](https://github.com/wilke/GoWe/commit/0f688854ee1cf8e5b37654b7f90277def6944a5f))

## [0.28.1](https://github.com/wilke/GoWe/compare/v0.28.0...v0.28.1) (2026-11-11)


### Bug Fixes

* **server:** give each local upload its own folder ([#350](https://github.com/wilke/GoWe/issues/350)) ([dc1b075](https://github.com/wilke/GoWe/commit/dc1b07542f3dd4ac8ce2415d7b3f49eef18f5409))
* **server:** keep the original filename in S3 upload keys ([#352](https://github.com/wilke/GoWe/issues/352)) ([58b1114](https://github.com/wilke/GoWe/commit/58b1114a0cb7ff1a51f23c7cfd3dea348d638f63))
* **worker:** stage secondaryFiles beside their primary file ([#353](https://github.com/wilke/GoWe/issues/353)) ([ab8b0ec](https://github.com/wilke/GoWe/commit/ab8b0ec73258944373d32ae0966c16f6ad7fed61))

## [0.28.0](https://github.com/wilke/GoWe/compare/v0.27.0...v0.28.0) (2026-11-11)


### Features

* **parser:** warn about undeclared, unused step inputs ([#347](https://github.com/wilke/GoWe/issues/347)) ([d698463](https://github.com/wilke/GoWe/commit/d698463476969ff733b7d293e6332fdc39038fd9))


### Bug Fixes

* **parser:** key external tools by file name and print validation details ([#346](https://github.com/wilke/GoWe/issues/346)) ([eb0610b](https://github.com/wilke/GoWe/commit/eb0610beeae2146517cfb1e6222c04bf775dd91d))

## [0.27.0](https://github.com/wilke/GoWe/compare/v0.26.1...v0.27.0) (2026-10-22)


### Features

* **cwl/esviritu:** weighted duplicate collapse, low_support flag, exemplar ties ([#340](https://github.com/wilke/GoWe/issues/340)) ([b24197b](https://github.com/wilke/GoWe/commit/b24197ba93829bfc673e1577103ab695ab5df396))


### Bug Fixes

* **cwl/esviritu:** count a read missing from the weights file once ([#342](https://github.com/wilke/GoWe/issues/342)) ([640f1dc](https://github.com/wilke/GoWe/commit/640f1dcb07913eb6c90044b948cc803aa2092b35))

## [0.26.1](https://github.com/wilke/GoWe/compare/v0.26.0...v0.26.1) (2026-10-17)


### Bug Fixes

* **scheduler:** keep the end of stderr in submission errors ([#338](https://github.com/wilke/GoWe/issues/338)) ([9759a32](https://github.com/wilke/GoWe/commit/9759a32846f54103179fd91534cad97c84bb0aa3))

## [0.26.0](https://github.com/wilke/GoWe/compare/v0.25.0...v0.26.0) (2026-10-16)


### Features

* **cwl/esviritu:** unique fragments and duplicates per detected virus ([#335](https://github.com/wilke/GoWe/issues/335)) ([0cd0654](https://github.com/wilke/GoWe/commit/0cd0654e2d98b7d0be9add0521ab6c5b408bf7fd))


### Bug Fixes

* **toolexec:** evaluate EnvVarRequirement with the real runtime context ([#336](https://github.com/wilke/GoWe/issues/336)) ([299aacb](https://github.com/wilke/GoWe/commit/299aacb02f6be9664d9e7e94f903cf251b6d19a1))

## [0.25.0](https://github.com/wilke/GoWe/compare/v0.24.0...v0.25.0) (2026-10-16)


### Features

* **cwl:** add Kraken2 tool and run-folder workflow ([#321](https://github.com/wilke/GoWe/issues/321)) ([ad9d5d9](https://github.com/wilke/GoWe/commit/ad9d5d9c78c678339ae033cba46a8cc93974e7c9))
* **cwl:** rRNA content tools (SILVA mapping, SortMeRNA) and run-folder workflows ([#322](https://github.com/wilke/GoWe/issues/322)) ([1c0ad93](https://github.com/wilke/GoWe/commit/1c0ad93e5ffd58f2500d0f3621cc486d691a81b3))
* **scheduler:** capacity-aware dispatch — evaluate resource expressions, gate checkout on worker caps ([#331](https://github.com/wilke/GoWe/issues/331)) ([e03a24e](https://github.com/wilke/GoWe/commit/e03a24e336269f283b05b24daaf9a2d13cee13a9))


### Bug Fixes

* **worker:** keep output directory layout on file:// stage-out; fail on collisions ([#333](https://github.com/wilke/GoWe/issues/333)) ([35f07c1](https://github.com/wilke/GoWe/commit/35f07c1e4ab2cf43fb6d7a5285c681514b4fb133))

## [0.24.0](https://github.com/wilke/GoWe/compare/v0.23.0...v0.24.0) (2026-10-14)


### Features

* **cwl:** add EsViritu tool and run-folder workflow ([#278](https://github.com/wilke/GoWe/issues/278)) ([fcbeb32](https://github.com/wilke/GoWe/commit/fcbeb32a9ebbc7673b0cb5f14666a19c3a0c6d76))


### Bug Fixes

* **cwl-runner:** apply ResourceRequirement to scatter iterations ([#319](https://github.com/wilke/GoWe/issues/319)) ([ac7b0c9](https://github.com/wilke/GoWe/commit/ac7b0c93bc37ad550fa99482c19246ac815cf96b))
* **cwl-runner:** print usage only for flag and argument errors ([#311](https://github.com/wilke/GoWe/issues/311)) ([0e56228](https://github.com/wilke/GoWe/commit/0e5622899c2e832d1925b6217c7290fa28312268))
* **cwl-runner:** resolve --image-dir for scattered steps ([#314](https://github.com/wilke/GoWe/issues/314)) ([511fd92](https://github.com/wilke/GoWe/commit/511fd9201a5f736e4a11d913e16c346413f99f7b))
* **cwltool:** validate tool outputs against declared types ([#315](https://github.com/wilke/GoWe/issues/315)) ([dc78fe4](https://github.com/wilke/GoWe/commit/dc78fe46b13f221a2d38edfe28baf8f77038d008))
* **toolexec:** mask stderr before cutting its tail, on a rune boundary ([#318](https://github.com/wilke/GoWe/issues/318)) ([7c36e79](https://github.com/wilke/GoWe/commit/7c36e792c43c9bbb7d211b333d9bb9ebc5bc6e4f))

## [0.23.0](https://github.com/wilke/GoWe/compare/v0.22.0...v0.23.0) (2026-10-14)


### Features

* **cwl-runner:** accept the worker's bind and env flags ([#306](https://github.com/wilke/GoWe/issues/306)) ([1cd16e1](https://github.com/wilke/GoWe/commit/1cd16e13aabf58dba938963a8c8806bb182ae77c))


### Bug Fixes

* **worker:** gate Apptainer --cpus/--memory on delegated cgroups ([#301](https://github.com/wilke/GoWe/issues/301)) ([e38f863](https://github.com/wilke/GoWe/commit/e38f86326906f26db701635d2492f988ca981324))

## [0.22.0](https://github.com/wilke/GoWe/compare/v0.21.0...v0.22.0) (2026-10-13)


### ⚠ BREAKING CHANGES

* tools that use gowe:Execution.inject_bvbrc_token no longer receive the user's token unless an administrator has blessed the tool with `gowe admin bless` (pinned image); unblessed submissions are refused at submit time with TOOL_NOT_BLESSED. gowe:Execution under `requirements` is rejected at registration. --token-inject-groups is now staging-only and deprecated. Bless the three bvbrc-* helper tools before submitting genome-analysis-pipeline; see docs/upgrading.md.

### Security

* add tool-blessing infrastructure (inert) ([#290](https://github.com/wilke/GoWe/issues/290)) ([2a3e96f](https://github.com/wilke/GoWe/commit/2a3e96f1bd4c7b4014689a8edf1af14334a0d651))
* bind worker keys to the workers they register ([#288](https://github.com/wilke/GoWe/issues/288)) ([6632b86](https://github.com/wilke/GoWe/commit/6632b866bb6f1d73939eb8beeffae168cb12929b))
* isolate tool environments and keep the worker key off argv ([#291](https://github.com/wilke/GoWe/issues/291)) ([3176b81](https://github.com/wilke/GoWe/commit/3176b816a8d0ca4922aad9012ab034e308e5e5ae))
* provider token reaches a tool only when the tool requests it and an admin blessed it ([#293](https://github.com/wilke/GoWe/issues/293)) ([cfeb0eb](https://github.com/wilke/GoWe/commit/cfeb0eb03bd0b42641acd49b55d67a435fcd046c))
* **worker:** inject the provider token only for blessed tasks with a verified image; drop it after the task ([#292](https://github.com/wilke/GoWe/issues/292)) ([70ede04](https://github.com/wilke/GoWe/commit/70ede0468c46f96927e872f726e3434675bb5ac0))
* **worker:** refuse GOWE_WORKER_KEY; fix 0.22 upgrade order ([#300](https://github.com/wilke/GoWe/issues/300)) ([83c58df](https://github.com/wilke/GoWe/commit/83c58dfdef4ed821d85e3240349433bee829b3fd))

## [0.21.0](https://github.com/wilke/GoWe/compare/v0.20.1...v0.21.0) (2026-09-24)


### Features

* validate CWL input values against their declared types ([#273](https://github.com/wilke/GoWe/issues/273)) ([#275](https://github.com/wilke/GoWe/issues/275)) ([09cb80a](https://github.com/wilke/GoWe/commit/09cb80aa273469e9611b2d720a80a902e0d8ff45))

## [0.20.1](https://github.com/wilke/GoWe/compare/v0.20.0...v0.20.1) (2026-09-17)


### Bug Fixes

* **scheduler:** keep pre-staging alive for RUNNING submissions; never activate before inputs are staged ([#270](https://github.com/wilke/GoWe/issues/270)) ([9cc555d](https://github.com/wilke/GoWe/commit/9cc555d7dd190b5658f2e868dcbed1e6e19ca616))

## [0.20.0](https://github.com/wilke/GoWe/compare/v0.19.0...v0.20.0) (2026-09-16)


### Features

* **secrets:** submission-time secrets — encrypted, opt-in delivery, retention policies ([#265](https://github.com/wilke/GoWe/issues/265)) ([590026c](https://github.com/wilke/GoWe/commit/590026ce2b4fce7aa785eb4f7d3cc6127ab4cb33))


### Bug Fixes

* **scheduler,server:** fail fast when workspace pre-staging fails; retry re-stages; reject non-ASCII ws:// paths ([#268](https://github.com/wilke/GoWe/issues/268)) ([660aa46](https://github.com/wilke/GoWe/commit/660aa46dfbc9921d1bcd225a2903ea60ad5acd9b))

## [0.19.0](https://github.com/wilke/GoWe/compare/v0.18.1...v0.19.0) (2026-09-09)


### Features

* **server,ui:** --base-path to mount the web UI behind a reverse-proxy path prefix ([#253](https://github.com/wilke/GoWe/issues/253)) ([df7e8e8](https://github.com/wilke/GoWe/commit/df7e8e87543e9ae510efc5d4d469a835ed34e839))
* **server:** user-authenticated fleet roster endpoint; warn when worker API is keyless ([#256](https://github.com/wilke/GoWe/issues/256)) ([0f7342e](https://github.com/wilke/GoWe/commit/0f7342ee2c65d44a637d39e5ac20b00102066be1))

## [0.18.1](https://github.com/wilke/GoWe/compare/v0.18.0...v0.18.1) (2026-09-04)


### Bug Fixes

* **store:** upsert in GetOrCreateUser to survive concurrent first logins ([#245](https://github.com/wilke/GoWe/issues/245)) ([61d551f](https://github.com/wilke/GoWe/commit/61d551f693b35e1218ee8fab773967897ef5222d))

## [0.18.0](https://github.com/wilke/GoWe/compare/v0.17.2...v0.18.0) (2026-09-04)


### ⚠ BREAKING CHANGES

* **server:** tokens that fail signature verification are rejected with 401. Deployments without outbound access to the BV-BRC key servers can set `--insecure-skip-token-verify` to restore the previous behavior.
* **worker,scheduler:** restore opt-in gate for BV-BRC token injection ([#229](https://github.com/wilke/GoWe/issues/229))

### Features

* **bvbrc,staging:** resolve wildcard-glob outputs and recursive ws:// directories; promote workspace staging to supported ([#223](https://github.com/wilke/GoWe/issues/223)) ([3025ad9](https://github.com/wilke/GoWe/commit/3025ad92445a32eab304c471b150bce6d8593a63))
* **server:** opt-in --cors-origins with proper preflight; document the reverse-proxy browser story ([#231](https://github.com/wilke/GoWe/issues/231)) ([f6c84de](https://github.com/wilke/GoWe/commit/f6c84de732feee16e4d2b4ec05b3e553f542a64b))
* **store,server,cli:** preserve as-submitted inputs; add gowe submit --label ([#242](https://github.com/wilke/GoWe/issues/242)) ([aad4cef](https://github.com/wilke/GoWe/commit/aad4cef7d2aaeb0f3658ae970df9d90ce2d7d40a))
* **ui,server:** expandable sub-workflow trees, timing panel, and Grafana link ([#235](https://github.com/wilke/GoWe/issues/235)) ([706270b](https://github.com/wilke/GoWe/commit/706270be30dd9e8143b7b3b968dc643be3cf11bf))
* **ui:** admin view — worker fleet, keys, output verification, redelivery, labels ([#234](https://github.com/wilke/GoWe/issues/234)) ([1d35eff](https://github.com/wilke/GoWe/commit/1d35eff7701ecf2b50b44dd2a8fc78f42f5d2299))


### Bug Fixes

* **scheduler:** stop hot-looping on orphaned step instances and missing workflows ([#232](https://github.com/wilke/GoWe/issues/232)) ([5e56b7f](https://github.com/wilke/GoWe/commit/5e56b7f32bd1756df47e80b5283546a2e09fa2c4))
* **server,store:** submissions list workflow filter matches all versions of a name ([#241](https://github.com/wilke/GoWe/issues/241)) ([1cea960](https://github.com/wilke/GoWe/commit/1cea960f0921ba59611e37cdf945c84e3faeae71))
* **server:** verify BV-BRC token signatures against pinned issuer keys ([#243](https://github.com/wilke/GoWe/issues/243)) ([a12f703](https://github.com/wilke/GoWe/commit/a12f7036c2cff893df3d5f3d937db9d0590e2ee0))
* **ui:** guard resume/recompute task transitions with CAS and submission-state gates ([#233](https://github.com/wilke/GoWe/issues/233)) ([3e7d22c](https://github.com/wilke/GoWe/commit/3e7d22ca767a11f85e7831222c7ffeac87feada9))
* **worker,scheduler:** restore opt-in gate for BV-BRC token injection ([#229](https://github.com/wilke/GoWe/issues/229)) ([3709601](https://github.com/wilke/GoWe/commit/3709601407c76923e9f59a817e5d2c1d3abf7c90))

## [0.17.2](https://github.com/wilke/GoWe/compare/v0.17.1...v0.17.2) (2026-09-02)


### Bug Fixes

* **scheduler:** annotate token-expiry and preflight failures; specific step errors win in submission messages ([#218](https://github.com/wilke/GoWe/issues/218)) ([153c2d9](https://github.com/wilke/GoWe/commit/153c2d9a875e1a011ef1da49d612175057f34056))
* **staging,server,cli:** verify transfer sizes and surface close/sync errors — no silent truncation ([#219](https://github.com/wilke/GoWe/issues/219)) ([b375948](https://github.com/wilke/GoWe/commit/b37594847f0be0abf2d0a34dcdbbb137437ba44e))
* **toolexec,cwloutput:** keep intentional basename renames on record outputs; fix stale dirname on renamed directories ([#217](https://github.com/wilke/GoWe/issues/217)) ([96ee609](https://github.com/wilke/GoWe/commit/96ee609015679e7649b1c4ac677b1ea6716e9a19))

## [0.17.1](https://github.com/wilke/GoWe/compare/v0.17.0...v0.17.1) (2026-09-02)


### Bug Fixes

* **cwloutput,toolexec,cli:** honor outputEval basename renames when staging outputs ([#213](https://github.com/wilke/GoWe/issues/213)) ([906ab2e](https://github.com/wilke/GoWe/commit/906ab2e96aea434495f4e7f473830f0e4ab89082))

## [0.17.0](https://github.com/wilke/GoWe/compare/v0.16.2...v0.17.0) (2026-09-02)


### Features

* **cli,server,worker,cwl-runner:** surface the stamped build version everywhere ([#209](https://github.com/wilke/GoWe/issues/209)) ([b46242a](https://github.com/wilke/GoWe/commit/b46242a74cca87c99d9c4054d2dbd01cf0cd165b))


### Bug Fixes

* **bundle,server,cli:** deterministic packing; version-aware dedup with --force; immutable workflow ids ([#207](https://github.com/wilke/GoWe/issues/207)) ([8d26ee0](https://github.com/wilke/GoWe/commit/8d26ee08a494e03963b6712a62e9a23f1538773d))
* **scheduler:** set StepInstance.Error on remaining silent-FAILED branches; fail ExpressionTool scatter on when-eval error ([#204](https://github.com/wilke/GoWe/issues/204)) ([2230698](https://github.com/wilke/GoWe/commit/2230698556fd0b1037f6c9f4acd98c0a4dd5e9a1))

## [0.16.2](https://github.com/wilke/GoWe/compare/v0.16.1...v0.16.2) (2026-09-01)


### Bug Fixes

* **cwlrunner:** parallelize nested scatter/sub-workflows; global -j cap; add --cores budget ([#202](https://github.com/wilke/GoWe/issues/202)) ([99ff8c2](https://github.com/wilke/GoWe/commit/99ff8c2a5ebc11b2d5bb9f8814ccff35f7b6add5))

## [0.16.1](https://github.com/wilke/GoWe/compare/v0.16.0...v0.16.1) (2026-09-01)


### Bug Fixes

* **scheduler,parser,stepinput:** honor step-level pickValue; stop skip-cascade on skipped deps ([#199](https://github.com/wilke/GoWe/issues/199)) ([7545d9e](https://github.com/wilke/GoWe/commit/7545d9e209a694413b301e50f358cd7f1356a7ce))
* **server:** report actual scheduler state in health endpoint ([#195](https://github.com/wilke/GoWe/issues/195)) ([5785287](https://github.com/wilke/GoWe/commit/5785287ccf3e7fc6dc83e418fb10f49323039153))

## [0.16.0](https://github.com/wilke/GoWe/compare/v0.15.0...v0.16.0) (2026-09-01)


### Features

* **scheduler,worker,server,store:** dispatch and staging attribution for timing ([#191](https://github.com/wilke/GoWe/issues/191)) ([90ef7f0](https://github.com/wilke/GoWe/commit/90ef7f0fbc3a56e2708810a1b7081454bdd71e7b))
* **server,cli,ui:** submission timing view ([#188](https://github.com/wilke/GoWe/issues/188)) ([c5e6fb9](https://github.com/wilke/GoWe/commit/c5e6fb96dfab8afea9ecf914b5a0352018874654))
* **server,scheduler,metrics:** Prometheus /metrics with bounded labels and exactly-once observation ([#192](https://github.com/wilke/GoWe/issues/192)) ([86801ef](https://github.com/wilke/GoWe/commit/86801efdc72c97d1fdda98a53962352bbc94c789)), closes [#185](https://github.com/wilke/GoWe/issues/185)


### Bug Fixes

* **scheduler,server,worker:** guarded task transitions and report validation ([#190](https://github.com/wilke/GoWe/issues/190)) ([0a8f595](https://github.com/wilke/GoWe/commit/0a8f595b8e36a50060ae8314994caa943e62e1d2)), closes [#160](https://github.com/wilke/GoWe/issues/160)

## [0.15.0](https://github.com/wilke/GoWe/compare/v0.14.0...v0.15.0) (2026-08-26)


### Features

* **scheduler:** non-blocking scatter-over-subworkflow via proxy tasks ([#167](https://github.com/wilke/GoWe/issues/167)) ([8a8b655](https://github.com/wilke/GoWe/commit/8a8b655a96ae0eb5feb362d468837408f6bf19f9)), closes [#164](https://github.com/wilke/GoWe/issues/164)
* **server,cli:** admin output verification and re-delivery ([#180](https://github.com/wilke/GoWe/issues/180)) ([a2e0a19](https://github.com/wilke/GoWe/commit/a2e0a19e2f044b36a13ddf1db811a2a4ce413fee)), closes [#175](https://github.com/wilke/GoWe/issues/175)
* **server,ui:** exclude child submissions from listings by default ([#169](https://github.com/wilke/GoWe/issues/169)) ([27774fa](https://github.com/wilke/GoWe/commit/27774fa88e34efb764062a4d427211c0f4593afc))


### Bug Fixes

* **bvbrc,mcp:** recorded Workspace fixtures, TS/Python parity, download-url tools ([#178](https://github.com/wilke/GoWe/issues/178)) ([73c9c05](https://github.com/wilke/GoWe/commit/73c9c05aa63856dbeac93eb48de4846c3c329207))
* **bvbrc,staging,cli:** verify Shock uploads and stream large files ([#177](https://github.com/wilke/GoWe/issues/177)) ([83de02d](https://github.com/wilke/GoWe/commit/83de02d1a3ce006be338552308384cd53776d995))
* **server:** synchronous cancel fan-out to sub-workflow child submissions ([#168](https://github.com/wilke/GoWe/issues/168)) ([1c1c4a9](https://github.com/wilke/GoWe/commit/1c1c4a92fb004f604568557692d86d3951f9d723))
* **staging:** upload stage-out bytes through Shock — JSON-inline content corrupts every binary file ([#172](https://github.com/wilke/GoWe/issues/172), [#171](https://github.com/wilke/GoWe/issues/171)) ([#174](https://github.com/wilke/GoWe/issues/174)) ([4a1305e](https://github.com/wilke/GoWe/commit/4a1305e88b14cc7f5ef7b09c519ca47a1f7d9043))
* **store,scheduler:** CAS submission finalize/activate + bounded list pagination ([#165](https://github.com/wilke/GoWe/issues/165)) ([e73c511](https://github.com/wilke/GoWe/commit/e73c511c5e5cf5d2f230539da4fd9df1582d1e21))
* **ui:** typed Workspace client with session identity, seekable uploads, size cap ([#179](https://github.com/wilke/GoWe/issues/179)) ([843837c](https://github.com/wilke/GoWe/commit/843837c0e84a462644c52cdc2d2eb48d6c776fc1))

## [0.14.0](https://github.com/wilke/GoWe/compare/v0.13.2...v0.14.0) (2026-08-09)


### Features

* **worker:** task-dir cleanup after success, with per-submission debug mode ([#158](https://github.com/wilke/GoWe/issues/158)) ([5f0d72f](https://github.com/wilke/GoWe/commit/5f0d72fb2c837f8cf54451367be06f2afd7e9d95)), closes [#157](https://github.com/wilke/GoWe/issues/157)

## [0.13.2](https://github.com/wilke/GoWe/compare/v0.13.1...v0.13.2) (2026-07-07)


### Bug Fixes

* **release:** per-binary archives so the release produces assets ([#152](https://github.com/wilke/GoWe/issues/152)) ([f531de5](https://github.com/wilke/GoWe/commit/f531de537b9a6e652527cc9fb1bbf0d3eed1ddd6))

## [0.13.1](https://github.com/wilke/GoWe/compare/v0.13.0...v0.13.1) (2026-07-07)


### Bug Fixes

* **release:** build gowe-worker for linux only ([#150](https://github.com/wilke/GoWe/issues/150)) ([89fce8b](https://github.com/wilke/GoWe/commit/89fce8ba681f3213917a2178374e9b8c37b3a6fd))
* **worker:** make total-memory detection cross-compile (unbreak release binaries) ([#151](https://github.com/wilke/GoWe/issues/151)) ([265ff51](https://github.com/wilke/GoWe/commit/265ff51410886beb5b41533d847b40d7a88e9c63))


### Security

* **tokencrypt:** bind at-rest token ciphertext to its row via enc:v2 AAD ([#147](https://github.com/wilke/GoWe/issues/147)) ([999ac96](https://github.com/wilke/GoWe/commit/999ac96d252d3c2d6c9607125d3a860bc9f1b42d))
* **worker-keys:** stop PATCH clobbering last_used_at; test admin gate ([#148](https://github.com/wilke/GoWe/issues/148)) ([3c81747](https://github.com/wilke/GoWe/commit/3c81747bf1b8d224ede4814adee6051c18e21ded))

## [0.13.0](https://github.com/wilke/GoWe/compare/v0.12.0...v0.13.0) (2026-07-07)


### Features

* add --env-file flag for non-secret container env vars ([d56a721](https://github.com/wilke/GoWe/commit/d56a72146cd22c32562cddfa952724d28ad3c9e4))
* add --output-destination flag to gowe submit ([d841c33](https://github.com/wilke/GoWe/commit/d841c332d6a240dadb6626b5fd92377ac1f020c1))
* add --workflow flag, fail submissions on output staging errors ([35071c8](https://github.com/wilke/GoWe/commit/35071c82d39afebee15dab41b79d788825422f90))
* add /workflows/{id}/inputs and /outputs convenience endpoints ([fe7c107](https://github.com/wilke/GoWe/commit/fe7c107e25953481eac3b653639efc52492e9b2b))
* add make dev target and enable workspace staging on server ([6f2911a](https://github.com/wilke/GoWe/commit/6f2911a097c1546e0546fcda1e6489cb86289131))
* add workflow labels with controlled vocabulary ([126b60b](https://github.com/wilke/GoWe/commit/126b60b11b592472d771b3922b70ecaf2dd740f4))
* admin active tasks view (API + UI) ([833bdae](https://github.com/wilke/GoWe/commit/833bdae0c7978db44724e1cc6fc957ed2ef7a30c))
* auto-create workspace directories on output staging ([9f71f11](https://github.com/wilke/GoWe/commit/9f71f11ed7f1d5379c8f5853cc85a8bbe4e6094d))
* blast-protein-search workflow via gowe://Homology ([ffc8f35](https://github.com/wilke/GoWe/commit/ffc8f35dafa45106778066c994bc42ab6d634cd6))
* BV-BRC executor populates task outputs from job result ([21e7e09](https://github.com/wilke/GoWe/commit/21e7e090ffd42e2e1abff0cf6587f5225f7d982f))
* CLI --workspace-upload flag for BV-BRC input staging ([b19742a](https://github.com/wilke/GoWe/commit/b19742a2e30c9dc4777363d30736b02ca96a5fe0))
* conditional container runtime registration and worker health summary ([585a7af](https://github.com/wilke/GoWe/commit/585a7afa0ec00ffd57d840a8c44912d2695b2c8c)), closes [#16](https://github.com/wilke/GoWe/issues/16)
* genome analysis pipeline (CGA → PhyloTree + cgMLST + WG-SNP) ([57ff1ca](https://github.com/wilke/GoWe/commit/57ff1ca5533001eb945e73ec804f5325d72dd05a))
* GPU workers prefer GPU tasks over CPU tasks during checkout ([91b08b7](https://github.com/wilke/GoWe/commit/91b08b718d7a23632fd860bc272af3050a53585a))
* GPU-aware task scheduling ([79ac2e9](https://github.com/wilke/GoWe/commit/79ac2e9513391abd156b3f9154da0301f3c37a7d))
* output catalog for BV-BRC apps and typed CWL output generation ([85faa2e](https://github.com/wilke/GoWe/commit/85faa2ef74b4af3b712fafbca6d0f0c57fa4a459))
* PATCH /workflows/{id}/labels endpoint and BV-BRC filter in UI ([20e28ad](https://github.com/wilke/GoWe/commit/20e28adbe61276730033ad8ec839f8873c68bd03))
* per-user submission isolation and workflow creator tracking ([f5fc72b](https://github.com/wilke/GoWe/commit/f5fc72b148e44e40db6481e7be9f91bcc7969f7e))
* per-user submission isolation and workflow creator tracking ([2071faf](https://github.com/wilke/GoWe/commit/2071fafe6bd9ddf61497d7f8053c280146182298))
* return exit code 33 for InplaceUpdateRequirement in server modes ([56a7c2b](https://github.com/wilke/GoWe/commit/56a7c2b9f00b9b2ea79f0427bcb0ad44039c8f51))
* **security:** per-worker keys — issuance, revocation, hashed-at-rest ([#139](https://github.com/wilke/GoWe/issues/139)) ([0fbbbb5](https://github.com/wilke/GoWe/commit/0fbbbb5a1b9b48ca3ac42c53ee3889e59a83544c))
* **server:** native TLS and TLS-aware Secure session cookies ([#136](https://github.com/wilke/GoWe/issues/136)) ([154c3e9](https://github.com/wilke/GoWe/commit/154c3e930bcef4e4135f2f2eb5de3f11617eb541))
* show creator on workflow cards and role badge in navbar ([c9f728e](https://github.com/wilke/GoWe/commit/c9f728e077950ea214c22c44d809300556888638))
* stuck task error propagation, retry endpoint, no wasted retries ([16e050b](https://github.com/wilke/GoWe/commit/16e050b25342a312b0aeca00b9a7ae08430a2926))
* stuck task error propagation, retry endpoint, no wasted retries ([707f5aa](https://github.com/wilke/GoWe/commit/707f5aad9a43a5fcc8bea9c8de7b177b34447388))
* support gowe:// references in workflow registration ([e3afd3a](https://github.com/wilke/GoWe/commit/e3afd3a2b751c24c8727ef7416f3a8abed963cee))
* support gowe:// URI references in workflow registration ([932ae16](https://github.com/wilke/GoWe/commit/932ae1691bfc1de23c7f8b09cd40ac7a8a9900cc))
* task priority for queue ordering ([84e7273](https://github.com/wilke/GoWe/commit/84e727326a070725857152a6e4a5b217eba7e935))
* typed CWL outputs for BV-BRC apps and executor output mapping ([11d918b](https://github.com/wilke/GoWe/commit/11d918bc130091df831e0562b289e6210290ba4e))
* typed outputs for BV-BRC analysis tools, inject_bvbrc_token hint ([2a3fd9f](https://github.com/wilke/GoWe/commit/2a3fd9f7d8b90bc6e5a3b49aa3fb12dc12987d4f))
* **ui,worker:** submission delete, workflow edit, log capture, scoped token injection ([#132](https://github.com/wilke/GoWe/issues/132)) ([6da014f](https://github.com/wilke/GoWe/commit/6da014f5f5ff67af58e1dd45a849ebe4c7f64d19))
* unified table navigation — search, sort, pagination across all list views ([e29d498](https://github.com/wilke/GoWe/commit/e29d498576e89b0b64a529b4994e085189369665))
* unified table navigation across all list views ([409667c](https://github.com/wilke/GoWe/commit/409667c46655d58945a7033f6debcc8354c69532))
* upload output manifest to workspace after staging ([3509082](https://github.com/wilke/GoWe/commit/35090824984715c141d2de613e2ac9c10ecc3d10))
* upload output manifest to workspace after staging ([79c3449](https://github.com/wilke/GoWe/commit/79c3449d5cc066a369d89776e5750ccafea13d17))
* **validator:** reject shell-style ${...} in outputBinding glob/outputEval ([f216c5b](https://github.com/wilke/GoWe/commit/f216c5ba1f69efe1882aa2f1d3a7429703100e50))
* wire query parameter parsing into all API list endpoints ([e43eee2](https://github.com/wilke/GoWe/commit/e43eee2fecc993234f1c5a8477a99a672eb66a18))
* wire query parameter parsing into API list endpoints ([8866a4c](https://github.com/wilke/GoWe/commit/8866a4cb69ac88087c82d1fbdcf16574b352af78))
* worker improvements, workspace staging, and full CWL v1.2 conformance ([cbdb469](https://github.com/wilke/GoWe/commit/cbdb4690c4f9fca690880f35c294a614f510d36b))
* workflow labels with controlled vocabulary ([6783f91](https://github.com/wilke/GoWe/commit/6783f91472a7ee136b98e1d4c00d286ef5d24592))


### Bug Fixes

* address PR review — Class comment, redundant search parse, filterQuery docs ([1892e69](https://github.com/wilke/GoWe/commit/1892e69183d51632354ecc2b451f27f7c12d104f))
* address PR review — deterministic graph order, ensureDir error handling ([c890ca3](https://github.com/wilke/GoWe/commit/c890ca3456b3666ae0a467e7ac23d91aa463b6a2))
* address PR review — json_each filter, key validation, URL escaping, test checks ([fd4cf2a](https://github.com/wilke/GoWe/commit/fd4cf2a12c534bb8a615f837eba9842ad25e85a9))
* address PR review — limit clamping, paged task tests, X-Max-Limit header ([9d11958](https://github.com/wilke/GoWe/commit/9d11958ef3d047b996656eec2878bc83bf70b71d))
* address PR review — request context, nil slices, worker summary test ([bde15eb](https://github.com/wilke/GoWe/commit/bde15eb3ae127484a881654f02d06d18c33fddc7))
* address PR review — restore API field, check marshal errors, add tests ([5f35e1d](https://github.com/wilke/GoWe/commit/5f35e1d8e920b0f649e207b42b22b52e7cbbaf31))
* address PR review — token sources, envelope note, error handling, argparse ([895efca](https://github.com/wilke/GoWe/commit/895efca1588574ea42dbd6b043221b2fbf10a193))
* allow literal File/Directory objects without path/location in validation ([804e929](https://github.com/wilke/GoWe/commit/804e929ba5900930fcdccad7bd6d45e4805b68a6))
* **bvbrc:** flatten File/Directory nested inside group/record params ([772f1ab](https://github.com/wilke/GoWe/commit/772f1abc334661aab3f27673e0d3b4b25a93c806))
* **bvbrc:** flatten File/Directory nested inside group/record params ([aa790cd](https://github.com/wilke/GoWe/commit/aa790cd2a72086d8049ff7e551c3842fd77295ea))
* cache URL query parse and hoist search normalization out of loops ([912ee40](https://github.com/wilke/GoWe/commit/912ee409bb04f9cfd1f1a25ccc915d6c0b492b22))
* **cli:** only skip upload for remote-URI directories, not file:// ([ba3bc5e](https://github.com/wilke/GoWe/commit/ba3bc5ea9e5ee83bb1d98ddd834fb87dfef2b60e))
* **cli:** only skip upload for remote-URI directories, not file:// ([6cbb606](https://github.com/wilke/GoWe/commit/6cbb606b490a6d980e8168e5a3ee3dc73d61d2a1))
* **cli:** preserve ws:// Directory location during input upload ([7f37b44](https://github.com/wilke/GoWe/commit/7f37b4406b113df0bc44f3a610a9ec672b6cdf02))
* **cli:** preserve ws:// Directory location during input upload ([35aadd9](https://github.com/wilke/GoWe/commit/35aadd9f597a13e03d435ae060cf90665bde7683))
* compute task_summary in API submission endpoints ([1052c0b](https://github.com/wilke/GoWe/commit/1052c0b1fd8079b96be8b416b4ff1fbbdfcec70f))
* container runtime availability checks & health endpoint worker summary ([1a0abca](https://github.com/wilke/GoWe/commit/1a0abca2d1d91a5f31d1866a8e55edf5c04baac7))
* default executor is now fallback, not override ([d75c21f](https://github.com/wilke/GoWe/commit/d75c21f055a52240a9424628cb256e4440fad85d))
* don't finalize submission while tasks have retries remaining ([8d566c7](https://github.com/wilke/GoWe/commit/8d566c74142ae93c28995444660c50167f1ae414))
* fetch BV-BRC job logs via task_info REST endpoint, strip null inputs ([336de46](https://github.com/wilke/GoWe/commit/336de469849feca2a05963f72a094bbc321e30cb))
* harden error handling, add per-tick caching, batch DB operations ([7f60343](https://github.com/wilke/GoWe/commit/7f60343fae2bd7ead3ea608d6b955b60359a458f))
* harden error handling, add per-tick caching, batch DB operations ([99871c8](https://github.com/wilke/GoWe/commit/99871c8ba8bd99249c09463b4ea10e97e9ebf4aa))
* Homology.cwl output globs and BLAST tuning params ([884ceb4](https://github.com/wilke/GoWe/commit/884ceb48f6b0b3b902d6bdf26fff3d5cf3610f51))
* **Homology:** output_path string type to bypass bundle ws:// mangling ([03df2ec](https://github.com/wilke/GoWe/commit/03df2ec1b5d99dc44e3a186bbbc70204f115171b))
* ignore all ensureDir errors during workspace output staging ([6e50fd0](https://github.com/wilke/GoWe/commit/6e50fd0c0cc85bee38b8b94b93972558cc178bd6))
* pass user token and output destination from UI submissions ([609bfa3](https://github.com/wilke/GoWe/commit/609bfa369dd6562b1103afb64543feed710d603f))
* re-mount DAG component after HTMX content swap ([aefa35b](https://github.com/wilke/GoWe/commit/aefa35bfeb0cc1b910dbb91d44febebffe04c299))
* reject File/Directory inputs with no path or location ([86c9d04](https://github.com/wilke/GoWe/commit/86c9d042efb43ee0ba52a0b77a9f23f19bbd104f)), closes [#99](https://github.com/wilke/GoWe/issues/99)
* replace deprecated PhylogeneticTree with CodonTree + PGFam wait gate ([aa981ea](https://github.com/wilke/GoWe/commit/aa981ea7131e9e356ad1e7f763016370960bdc3b))
* resolve File inputs to path strings in BV-BRC executor ([f73c971](https://github.com/wilke/GoWe/commit/f73c9718c7846db76ed24f4ba1f4e9b26c990185))
* **resolvers:** preserve ws:// and shock:// URIs in File/Directory locations ([7922a57](https://github.com/wilke/GoWe/commit/7922a57e843afefc0c1b78d6b8633a178aa8d412))
* **resolvers:** preserve ws:// and shock:// URIs in File/Directory locations ([e79a5b7](https://github.com/wilke/GoWe/commit/e79a5b76bb1ff822e50dadf8f4a5180a05961698)), closes [#117](https://github.com/wilke/GoWe/issues/117)
* scatter inputs, BV-BRC utility tools, workflow naming, UI colors ([baa9903](https://github.com/wilke/GoWe/commit/baa99035f20e1eac0eb8344a4dbc6f033feeee8d))
* **scheduler:** embed user token on BV-BRC tasks regardless of staging mode ([f6deb8b](https://github.com/wilke/GoWe/commit/f6deb8be4d64920455b07a7a69a3ab091ce5336a))
* send stored auth token with all CLI requests ([c0db1eb](https://github.com/wilke/GoWe/commit/c0db1eb3d10d4f7937cfedc9c51aca8a3c7f1ff2))
* show static duration for completed tasks instead of live clock ([31d3b13](https://github.com/wilke/GoWe/commit/31d3b13bd3bed82a3d1dea819ad7686ee5637df7))
* skip embedding user token in tasks when server-side staging is active ([80806ae](https://github.com/wilke/GoWe/commit/80806ae9029338412dde869bd695cfb1c44b7d13))
* strip credentials from task API responses ([61182b9](https://github.com/wilke/GoWe/commit/61182b9fd756e5f323dfa4c485a407bd500b1a99))
* treat batch step-instance failure as hard error, clamp task count ([de7526b](https://github.com/wilke/GoWe/commit/de7526b381e4092e66e5af342ef90cdcb94dedf8))
* use workflow names as graph IDs in gowe:// reference resolution ([00db86a](https://github.com/wilke/GoWe/commit/00db86aaecaebfd18449267c3b8e31649ea012e9))
* **validator:** accept valid CWL ${...} JavaScript expression bodies ([da0113a](https://github.com/wilke/GoWe/commit/da0113a67a46cd084e766ac4c47dec4d70275ec6))
* **validator:** accept valid CWL ${...} JavaScript expression bodies ([d74fd62](https://github.com/wilke/GoWe/commit/d74fd62079cae4ed356d4fefb08a69a950770654)), closes [#120](https://github.com/wilke/GoWe/issues/120)
* **worker:** reconcile orphaned tasks and cancel running tasks via heartbeat ([20b6951](https://github.com/wilke/GoWe/commit/20b69514f41a2ffacb7794ba704e2e759d48fd3b))
* **worker:** reconcile orphaned tasks and cancel running tasks via heartbeat ([1888a39](https://github.com/wilke/GoWe/commit/1888a39088bdde99d3d76090c6e9295000d15ce7))


### Security

* encrypt provider tokens at rest (AES-256-GCM) ([#138](https://github.com/wilke/GoWe/issues/138)) ([c7c4723](https://github.com/wilke/GoWe/commit/c7c4723756187420c89549a067e20b74a9151621))
