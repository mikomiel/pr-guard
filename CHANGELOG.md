# Changelog

## [0.5.0](https://github.com/mikomiel/pr-guard/compare/v0.4.0...v0.5.0) (2026-12-25)


### Features

* say on stderr why a backend program failed ([#94](https://github.com/mikomiel/pr-guard/issues/94)) ([400bd14](https://github.com/mikomiel/pr-guard/commit/400bd143d7ef1688587f370a1c0ae8ac4696d2de))

## [0.4.0](https://github.com/mikomiel/pr-guard/compare/v0.3.0...v0.4.0) (2026-12-24)


### Features

* let hold say why a pull request is held ([#91](https://github.com/mikomiel/pr-guard/issues/91)) ([2c0739f](https://github.com/mikomiel/pr-guard/commit/2c0739faf646cf98a671235c7a23df08d1d01a93))

## [0.3.0](https://github.com/mikomiel/pr-guard/compare/v0.2.0...v0.3.0) (2026-12-24)


### Features

* allow long requests and wait until a pull request is settled ([#86](https://github.com/mikomiel/pr-guard/issues/86)) ([4060e33](https://github.com/mikomiel/pr-guard/commit/4060e33e2a1a79664b05dfcd7f92a2a8167cbcdd))
* **contract:** define how to refresh a workspace and resolve conflicts ([#85](https://github.com/mikomiel/pr-guard/issues/85)) ([bdf8ca9](https://github.com/mikomiel/pr-guard/commit/bdf8ca90758538bb88ad031152e78e0767fd1fd7))
* **contract:** define how to retire a workspace without losing work ([#84](https://github.com/mikomiel/pr-guard/issues/84)) ([9c9232b](https://github.com/mikomiel/pr-guard/commit/9c9232b6b5e9a42059d99672f1fb5c757419753b))
* define hold and release_hold ([#75](https://github.com/mikomiel/pr-guard/issues/75)) ([09ea691](https://github.com/mikomiel/pr-guard/commit/09ea69153a0fdc937ed5d39b7e01dd20327cb742))
* let a client claim a workspace after a reconnect ([#87](https://github.com/mikomiel/pr-guard/issues/87)) ([61eb8d8](https://github.com/mikomiel/pr-guard/commit/61eb8d8b49cc062db41d304ddb4ddb8ea1164719))
* let a client hold a pull request and release its hold ([#88](https://github.com/mikomiel/pr-guard/issues/88)) ([c7fb063](https://github.com/mikomiel/pr-guard/commit/c7fb0636bcf9c56a40fd1e9145d2e225c0746c6d))
* let a client publish a workspace ([#90](https://github.com/mikomiel/pr-guard/issues/90)) ([243ee32](https://github.com/mikomiel/pr-guard/commit/243ee320c018c77c1bc1531bb25d4f7b63cd4a44))
* let a client refresh, resolve and retire a workspace ([#89](https://github.com/mikomiel/pr-guard/issues/89)) ([720edab](https://github.com/mikomiel/pr-guard/commit/720edab3b566305b93e41a8bf18bbd6454528af9))
* offer prepare and preview with a backend program ([#77](https://github.com/mikomiel/pr-guard/issues/77)) ([03332fa](https://github.com/mikomiel/pr-guard/commit/03332fa06e2579679a189ecbbd3e86061cae6141))
* publish with a title, a body and inputs ([#81](https://github.com/mikomiel/pr-guard/issues/81)) ([7fd9b32](https://github.com/mikomiel/pr-guard/commit/7fd9b32a7aeb6f7d3ca0fdef2a1dc4c78b936b00))
* say what a publication needs ([#80](https://github.com/mikomiel/pr-guard/issues/80)) ([f69af99](https://github.com/mikomiel/pr-guard/commit/f69af995259bc5f25a5336baae1e610def9f226a))
* say what a pull request needs next, with findings and log excerpts ([#83](https://github.com/mikomiel/pr-guard/issues/83)) ([c8ba60d](https://github.com/mikomiel/pr-guard/commit/c8ba60d780602f996b0e05fc936d044a2c34ea30))

## [0.2.0](https://github.com/mikomiel/pr-guard/compare/v0.1.0...v0.2.0) (2026-12-23)


### Features

* answer reads from a backend program of your choice ([#68](https://github.com/mikomiel/pr-guard/issues/68)) ([016ccee](https://github.com/mikomiel/pr-guard/commit/016ccee5e5358412213046d5daf3ba50cf25abb1))

## 0.1.0 (2026-12-22)


### Features

* add CLI help, doctor checks and tool listing ([#45](https://github.com/mikomiel/pr-guard/issues/45)) ([d3e48aa](https://github.com/mikomiel/pr-guard/commit/d3e48aaa7d0eeeaf79abaa80b7277ebb8cc8ea4f))
* add version, doctor and named reads to the CLI ([#26](https://github.com/mikomiel/pr-guard/issues/26)) ([266979f](https://github.com/mikomiel/pr-guard/commit/266979fc58b3b1d21ee5c78f2c6812831aacb647))
* bind publication to validated workspace state ([#32](https://github.com/mikomiel/pr-guard/issues/32)) ([07ec041](https://github.com/mikomiel/pr-guard/commit/07ec0418a842727220bcdf55057241c7213096ce))
* cover the read-only MCP workflow with synthetic data ([#22](https://github.com/mikomiel/pr-guard/issues/22)) ([84dec5d](https://github.com/mikomiel/pr-guard/commit/84dec5dec52c83b648f75d0a0a381d13e6ed22a3))
* define how a connection claims a workspace ([#59](https://github.com/mikomiel/pr-guard/issues/59)) ([dbabbbb](https://github.com/mikomiel/pr-guard/commit/dbabbbbfc17db7bdc9dc1a402e1c3393da35e8ea))
* define workspace preparation and test isolated worktrees ([#30](https://github.com/mikomiel/pr-guard/issues/30)) ([df44511](https://github.com/mikomiel/pr-guard/commit/df44511603ea669426ad6f7a945a9a564edf9248))
* name the repository in reads and let backends own their limits ([#56](https://github.com/mikomiel/pr-guard/issues/56)) ([98937ea](https://github.com/mikomiel/pr-guard/commit/98937ea53b20c740cb4dee1b31e06423ef891079))
* preview workspace changes and missing publication evidence ([#31](https://github.com/mikomiel/pr-guard/issues/31)) ([638ae81](https://github.com/mikomiel/pr-guard/commit/638ae81ba224b751eb8ad70d2a48431263f7009c))
* publish releases with ready-to-run binaries ([#34](https://github.com/mikomiel/pr-guard/issues/34)) ([6bc30d3](https://github.com/mikomiel/pr-guard/commit/6bc30d311f75a689920de82e2e934420c7094d6c))
* resolve one compatible backend per MCP request ([#27](https://github.com/mikomiel/pr-guard/issues/27)) ([cf931d2](https://github.com/mikomiel/pr-guard/commit/cf931d28c937f9cc69ec9713c2c452e6a1649c54))
* say why a request was refused or invalid ([#55](https://github.com/mikomiel/pr-guard/issues/55)) ([ab7ffec](https://github.com/mikomiel/pr-guard/commit/ab7ffeca6a2d69d52f735d0268c812ca85708418))
* serve a synthetic pull request status over MCP stdio ([#6](https://github.com/mikomiel/pr-guard/issues/6)) ([448e40e](https://github.com/mikomiel/pr-guard/commit/448e40e073bb02bf46db6e3b124c682fffd7d3d1))
* settle the read result shapes ([#58](https://github.com/mikomiel/pr-guard/issues/58)) ([0748d4f](https://github.com/mikomiel/pr-guard/commit/0748d4fbc696248825a6c1ded7f2d71ef42927fa))
* share a versioned read contract across MCP and CLI clients ([#25](https://github.com/mikomiel/pr-guard/issues/25)) ([1a55f90](https://github.com/mikomiel/pr-guard/commit/1a55f90f365436c8fcda7b6a89456a476699774d))


### Bug Fixes

* **ci:** relay pull request events without write permissions ([#28](https://github.com/mikomiel/pr-guard/issues/28)) ([feca3de](https://github.com/mikomiel/pr-guard/commit/feca3dee89f6f0803fcb1583a101af3e3b14c0c3))


### Performance Improvements

* benchmark the example backend, stdio adapter and bridge ([#24](https://github.com/mikomiel/pr-guard/issues/24)) ([02ad1cb](https://github.com/mikomiel/pr-guard/commit/02ad1cbe0322c5b89dca2c7d8228ecd7e8d2e745))
