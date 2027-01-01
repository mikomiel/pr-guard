# Changelog

## [0.15.0](https://github.com/mikomiel/pr-guard/compare/v0.14.1...v0.15.0) (2027-01-01)


### Features

* **backend:** split a long review text into more findings ([#437](https://github.com/mikomiel/pr-guard/issues/437)) ([a800d8c](https://github.com/mikomiel/pr-guard/commit/a800d8c3d357459e5bdb7cf0904deafec2cef229))
* **gitlab:** add GitLab client, nested path encoding, Probe, and pagination ([#431](https://github.com/mikomiel/pr-guard/issues/431)) ([76436b1](https://github.com/mikomiel/pr-guard/commit/76436b1368ee67454c8c7cff326f949cebe03796))
* **gitlab:** add HistoryReader for merge request label history ([#438](https://github.com/mikomiel/pr-guard/issues/438)) ([6038d42](https://github.com/mikomiel/pr-guard/commit/6038d42a49dd61d05761fe7e9885ffdb041ffeb2))
* **gitlab:** add Pull, Pulls, and PullsInto with stale-head guard ([#435](https://github.com/mikomiel/pr-guard/issues/435)) ([66544aa](https://github.com/mikomiel/pr-guard/commit/66544aa0bae96490004a208a4460257ac8a89fe4))
* **gitlab:** add Reviews reader for reviewers and merge request notes ([#436](https://github.com/mikomiel/pr-guard/issues/436)) ([b34f2d7](https://github.com/mikomiel/pr-guard/commit/b34f2d7a7c742178bd4ea0f4c846776e130db6a3))
* **gitlab:** add Statuses reader and allow_failure tests ([#434](https://github.com/mikomiel/pr-guard/issues/434)) ([e2eae83](https://github.com/mikomiel/pr-guard/commit/e2eae839cd8044526b729a766b3b59297c1ab428))
* **gitlab:** add Writer and forgetest.TestWriter suite ([#444](https://github.com/mikomiel/pr-guard/issues/444)) ([b65b39a](https://github.com/mikomiel/pr-guard/commit/b65b39a017a80dcdac0338b42dd924dfdb75e3e9))
* **gitlab:** enable writes in forge, open, config, and cli ([#447](https://github.com/mikomiel/pr-guard/issues/447)) ([dc5a05b](https://github.com/mikomiel/pr-guard/commit/dc5a05bd8537ece061946bb0f71d32913e69b571))
* **gitlab:** register read-only gitlab forge kind in open, config, and cli ([#443](https://github.com/mikomiel/pr-guard/issues/443)) ([766df37](https://github.com/mikomiel/pr-guard/commit/766df375c1140c663d02575b96e98c658597f2cd))


### Bug Fixes

* **tls,wait:** forward CA env to backend/git and refresh token.file on 401 ([#450](https://github.com/mikomiel/pr-guard/issues/450)) ([6b65896](https://github.com/mikomiel/pr-guard/commit/6b65896a1d94d02c8fd95a8da7f0e1a0bc99af25)), refs [#439](https://github.com/mikomiel/pr-guard/issues/439)

## [0.14.1](https://github.com/mikomiel/pr-guard/compare/v0.14.0...v0.14.1) (2026-12-31)


### Bug Fixes

* **github:** name the rate limit of a refused write ([#428](https://github.com/mikomiel/pr-guard/issues/428)) ([5d78528](https://github.com/mikomiel/pr-guard/commit/5d7852893b9a7842cfee6867feef42f32e2d9fac))

## [0.14.0](https://github.com/mikomiel/pr-guard/compare/v0.13.2...v0.14.0) (2026-12-31)


### Features

* **github:** add bounded ETag conditional polling and conflict-unknown wait test ([#412](https://github.com/mikomiel/pr-guard/issues/412)) ([96a81b2](https://github.com/mikomiel/pr-guard/commit/96a81b20831dafbe7aa2e77f712481b963bb5102))
* **github:** implement BaseReader PullsInto ([#417](https://github.com/mikomiel/pr-guard/issues/417)) ([d7398b4](https://github.com/mikomiel/pr-guard/commit/d7398b4cdafb0c0fe1b334d960e27eeb014123f1))
* **github:** implement HistoryReader and enable GitHub writes ([#420](https://github.com/mikomiel/pr-guard/issues/420)) ([58f8020](https://github.com/mikomiel/pr-guard/commit/58f80208fb973a5fb9655006045749956203d02d))
* **github:** implement JobReader with safe 302 Actions log download ([#414](https://github.com/mikomiel/pr-guard/issues/414)) ([5300e64](https://github.com/mikomiel/pr-guard/commit/5300e64fa10ac41df8dfdad2161406e528414158))
* **github:** implement Writer and wire shared writer suite ([#419](https://github.com/mikomiel/pr-guard/issues/419)) ([49b7e6d](https://github.com/mikomiel/pr-guard/commit/49b7e6d2e4e37a97c3045eef69ce10c1409e3e49))


### Bug Fixes

* **github:** see the page that follows a full last page ([#424](https://github.com/mikomiel/pr-guard/issues/424)) ([cf6116b](https://github.com/mikomiel/pr-guard/commit/cf6116bb837ee3a78572edfcb530d3c12fea6fee))

## [0.13.2](https://github.com/mikomiel/pr-guard/compare/v0.13.1...v0.13.2) (2026-12-30)


### Bug Fixes

* **cli:** refuse downgrades from prerelease and changed builds ([#401](https://github.com/mikomiel/pr-guard/issues/401)) ([955635b](https://github.com/mikomiel/pr-guard/commit/955635b41dd92b619cfbb70ae68240e983da08cc))
* **init:** require --url for forgejo and polish quick-start docs ([#405](https://github.com/mikomiel/pr-guard/issues/405)) ([292ec99](https://github.com/mikomiel/pr-guard/commit/292ec999da24abf7f7ca05526f9ac5d0060c94d5))

## [0.13.1](https://github.com/mikomiel/pr-guard/compare/v0.13.0...v0.13.1) (2026-12-30)


### Bug Fixes

* classify uvx cache runs separately from claude_plugin ([#390](https://github.com/mikomiel/pr-guard/issues/390)) ([6c73440](https://github.com/mikomiel/pr-guard/commit/6c734408b59bda2181872b89c180fbeeebe3fc00))
* **release:** wait for binaries and windows checks before PyPI upload ([#393](https://github.com/mikomiel/pr-guard/issues/393)) ([f1a9c75](https://github.com/mikomiel/pr-guard/commit/f1a9c75e58877e851a54468cd109311932f5397b))
* use pull ref for closed Forgejo PRs and fix closed-PR hint ([#391](https://github.com/mikomiel/pr-guard/issues/391)) ([5ea3baa](https://github.com/mikomiel/pr-guard/commit/5ea3baaae9d4c0451199ba70fe5fc9defdaf002e))

## [0.13.0](https://github.com/mikomiel/pr-guard/compare/v0.12.0...v0.13.0) (2026-12-30)


### Features

* **adapter:** wire compact read args, op-aware refusal hints, and claim wording ([#365](https://github.com/mikomiel/pr-guard/issues/365)) ([a456463](https://github.com/mikomiel/pr-guard/commit/a4564632ecc780153ae0fdd24d7b57c611c696e1))
* **backend:** honor compact read filters, populate next_step_reason, and refine skill ([#373](https://github.com/mikomiel/pr-guard/issues/373)) ([3086ae9](https://github.com/mikomiel/pr-guard/commit/3086ae947d409ab2c62caa5aefc3d1df1eae0215))
* **cli:** add attested standalone pr-guard update ([#358](https://github.com/mikomiel/pr-guard/issues/358)) ([b5558f6](https://github.com/mikomiel/pr-guard/commit/b5558f66bcebbca5718a2422046734e96085b76e))
* **cli:** add hardened read-only check-update command and update help ([#356](https://github.com/mikomiel/pr-guard/issues/356)) ([d338f79](https://github.com/mikomiel/pr-guard/commit/d338f792eb138f31b0fdbf4e0ca4ed229bcf95df))
* **cli:** support the pi target in install-skill ([#372](https://github.com/mikomiel/pr-guard/issues/372)) ([4d77dd6](https://github.com/mikomiel/pr-guard/commit/4d77dd62a6a63144882a26689ae829d96899a579))
* **cli:** wire config init and opt-in doctor --probe ([#378](https://github.com/mikomiel/pr-guard/issues/378)) ([70b7520](https://github.com/mikomiel/pr-guard/commit/70b752076d9e820f4c4ded8bba1cf437bbde4336))
* **contract:** add compact read filters and pull state next_step_reason ([#359](https://github.com/mikomiel/pr-guard/issues/359)) ([18efe5b](https://github.com/mikomiel/pr-guard/commit/18efe5be0ceee08d82f4d387f70d1746b77257ca))
* **mcp:** add capability-aware MCP prompts and strengthen compact read test ([#379](https://github.com/mikomiel/pr-guard/issues/379)) ([03135f6](https://github.com/mikomiel/pr-guard/commit/03135f64cf1639c654e3de9b33c2555ad904bb10))
* **mcp:** add server instructions, embedded SKILL.md resource, and install-skill ([#351](https://github.com/mikomiel/pr-guard/issues/351)) ([fe1fc92](https://github.com/mikomiel/pr-guard/commit/fe1fc928df7042ba309cb1bfec305aaeff334afb))
* **mcp:** omit hold tools when forge.hold_label is unset ([#357](https://github.com/mikomiel/pr-guard/issues/357)) ([49ad398](https://github.com/mikomiel/pr-guard/commit/49ad398b09e0c2c3529ce87828fd8eae54194095))
* **mcp:** slim tool definitions and add actionable refusal hints ([#355](https://github.com/mikomiel/pr-guard/issues/355)) ([220cede](https://github.com/mikomiel/pr-guard/commit/220cedeb9b07c48ab30c6d8812cc7c1953e1f97a))
* **onboarding:** add starter config generator, forge probe, and server.json ([#363](https://github.com/mikomiel/pr-guard/issues/363)) ([60ec6ae](https://github.com/mikomiel/pr-guard/commit/60ec6ae923422422a8fb02e3a2625f4ab2043037))
* **release:** add deterministic PyPI wheel builder and PR check workflow ([#354](https://github.com/mikomiel/pr-guard/issues/354)) ([705987d](https://github.com/mikomiel/pr-guard/commit/705987df77caf05703624bd85bf8917a41b47d74))
* ship Windows release archives and wheels ([#377](https://github.com/mikomiel/pr-guard/issues/377)) ([dc8cd2f](https://github.com/mikomiel/pr-guard/commit/dc8cd2f8828621e1d31d05a2d573c571d47b45c5))


### Bug Fixes

* **cli:** add --version alias and clarify path and argument diagnostics ([#344](https://github.com/mikomiel/pr-guard/issues/344)) ([7fb04c8](https://github.com/mikomiel/pr-guard/commit/7fb04c86ec8f90e8fa9f2b304e956018faf36eb9))
* **cli:** clean up staged update binary and detect markerless containers ([#364](https://github.com/mikomiel/pr-guard/issues/364)) ([329800a](https://github.com/mikomiel/pr-guard/commit/329800a5375482c767f9a8d2a2935bf1561b73e6))
* **workspace:** honor createLimit hook in cleanup and widen slow-remote test bound ([#366](https://github.com/mikomiel/pr-guard/issues/366)) ([589e404](https://github.com/mikomiel/pr-guard/commit/589e40422b2d9f837d327a9a79fefa9672f8525d))


### Performance Improvements

* **backend:** add context-scoped test hooks across core operations ([#345](https://github.com/mikomiel/pr-guard/issues/345)) ([37498a7](https://github.com/mikomiel/pr-guard/commit/37498a74592750c4ed50ade83d9c6a700492030e))
* **backend:** parallelize remaining backend tests and route helpers via fixture ([#353](https://github.com/mikomiel/pr-guard/issues/353)) ([d38b69b](https://github.com/mikomiel/pr-guard/commit/d38b69b0dab727974025949286b0168a707356e1))
* **backend:** wire remaining context hooks and parallelize top tests ([#350](https://github.com/mikomiel/pr-guard/issues/350)) ([3c5d0ca](https://github.com/mikomiel/pr-guard/commit/3c5d0ca181b235e11d26e175c9db96ee8fddba96))
* **cmd:** reuse compiled test binaries across cmd/pr-guard tests ([#348](https://github.com/mikomiel/pr-guard/issues/348)) ([540146a](https://github.com/mikomiel/pr-guard/commit/540146a79fc17e6e5369813247c57162a69d224d))
* **gitcmd:** stream submodule scan and cache verified config and index ([#341](https://github.com/mikomiel/pr-guard/issues/341)) ([de68a07](https://github.com/mikomiel/pr-guard/commit/de68a07c9e4f1c4a7b7a94730c3dd7df9a96742a))
* **runtime:** bound backend GOMEMLIMIT, avoid preview fsyncs, add RSS guard ([#349](https://github.com/mikomiel/pr-guard/issues/349)) ([4966d5d](https://github.com/mikomiel/pr-guard/commit/4966d5d2acc2560e7b71c0f920eb6d19316f3750))
* **workspace:** add context-scoped test hooks and parallelize top tests ([#342](https://github.com/mikomiel/pr-guard/issues/342)) ([1bb9863](https://github.com/mikomiel/pr-guard/commit/1bb98635b00ab642b6c82d9c73a0d099db90acf3))
* **workspace:** parallelize remaining workspace test files ([#347](https://github.com/mikomiel/pr-guard/issues/347)) ([ff2a992](https://github.com/mikomiel/pr-guard/commit/ff2a992317dfbab3c192fd52ec70c5108fe5856d))

## [0.12.0](https://github.com/mikomiel/pr-guard/compare/v0.11.0...v0.12.0) (2026-12-29)


### Features

* **adapter:** make max_programs and max_waits configurable ([#311](https://github.com/mikomiel/pr-guard/issues/311)) ([b3d526f](https://github.com/mikomiel/pr-guard/commit/b3d526f81a8505bfb8852b011b6d2efa740d7f7c))
* allow verified public CA PEM bundles in recreatable directories ([#308](https://github.com/mikomiel/pr-guard/issues/308)) ([6b20317](https://github.com/mikomiel/pr-guard/commit/6b203178b968e8a3de7101e1760d24a7958d1db5))
* **config,backend:** declare repository inputs and preserve client name ([#327](https://github.com/mikomiel/pr-guard/issues/327)) ([5512295](https://github.com/mikomiel/pr-guard/commit/5512295f3b856d021c1a172e380528a325588038))
* **hook,publish,backend:** pass hook context and preserve multi-commit PR descriptions ([#330](https://github.com/mikomiel/pr-guard/issues/330)) ([a7fcbdd](https://github.com/mikomiel/pr-guard/commit/a7fcbddbeb1722147c36c57d7ad411e3ec661ad7))
* support per-repository workspace_dir across config, backend and CLI ([#321](https://github.com/mikomiel/pr-guard/issues/321)) ([3c2c46b](https://github.com/mikomiel/pr-guard/commit/3c2c46b05d7a1b0797e5f8bb0a2a8138b41a19e2))
* **workspace,cli:** prune unreachable bare-clone objects during cleanup ([#328](https://github.com/mikomiel/pr-guard/issues/328)) ([85e0502](https://github.com/mikomiel/pr-guard/commit/85e0502a4ba2d5c94b21608dbe424c95fce11a17))
* **workspace:** allow bare-clone repack/prune and collect prune reachability roots ([#326](https://github.com/mikomiel/pr-guard/issues/326)) ([0cd3af5](https://github.com/mikomiel/pr-guard/commit/0cd3af5c3360c0174a966406d8be50865685c82c))
* **workspace:** support per-repository workspace roots ([#318](https://github.com/mikomiel/pr-guard/issues/318)) ([a9942ef](https://github.com/mikomiel/pr-guard/commit/a9942efb2c950bbfc4930c5ad82f513e7f87adc5))


### Bug Fixes

* **backend,workspace,forge:** harden error propagation, prune lock cleanup and hidden path checks ([#333](https://github.com/mikomiel/pr-guard/issues/333)) ([ab6c92d](https://github.com/mikomiel/pr-guard/commit/ab6c92d7f01c36bd23803f150b30aa4030ba6395))
* **backend:** probe cross-host Forgejo conflicts without a local workspace ([#313](https://github.com/mikomiel/pr-guard/issues/313)) ([293b0c7](https://github.com/mikomiel/pr-guard/commit/293b0c78ba5b2f2551e2d612ba60497cd4c9e7ff))
* **backend:** refresh command token on 401 and decouple canceled job check ([#312](https://github.com/mikomiel/pr-guard/issues/312)) ([42a833e](https://github.com/mikomiel/pr-guard/commit/42a833e29ba3858a900d2eba487479305fef5b45))
* **config,adapter,cli:** validate hold_label, hide GitHub workspace tools and fix CLI flags ([#331](https://github.com/mikomiel/pr-guard/issues/331)) ([903be6a](https://github.com/mikomiel/pr-guard/commit/903be6a86aa61f47d40fe8bc5b23039146370350))
* harden Linux in-use checks, retire ordering, error text, and read-only cleanup ([#302](https://github.com/mikomiel/pr-guard/issues/302)) ([43de0a3](https://github.com/mikomiel/pr-guard/commit/43de0a34887342c2c0c7e2b6cb67f21409bd5fe3))
* harden OpenRoot checks, archive scan order, and hold checks ([#304](https://github.com/mikomiel/pr-guard/issues/304)) ([399fe8d](https://github.com/mikomiel/pr-guard/commit/399fe8d569ce79cd1d8fe1ea1597c574e724c551))
* harden resolve abort, git in-progress detection, and merge recovery ([#307](https://github.com/mikomiel/pr-guard/issues/307)) ([0ee9b4b](https://github.com/mikomiel/pr-guard/commit/0ee9b4baeb6973252fba480833b80c072a5f73df))
* keep interrupted retire unresolved and avoid self-locking views ([#296](https://github.com/mikomiel/pr-guard/issues/296)) ([9326d1f](https://github.com/mikomiel/pr-guard/commit/9326d1f7bd3ab23df53230ea5782250ac77d0d46))
* **nextstep:** wait on active CI before stale change requests ([#316](https://github.com/mikomiel/pr-guard/issues/316)) ([fbe50c0](https://github.com/mikomiel/pr-guard/commit/fbe50c0580f24ce7c838c6faeea9884f168d59d0))
* paginate Forgejo reviews and history and fail fast on oversized waits ([#309](https://github.com/mikomiel/pr-guard/issues/309)) ([4570837](https://github.com/mikomiel/pr-guard/commit/4570837953ed3c8bd945d7b7f0e303886680a6a2))
* refuse duplicate pull requests after a branch pull request closes ([#297](https://github.com/mikomiel/pr-guard/issues/297)) ([33558c7](https://github.com/mikomiel/pr-guard/commit/33558c79878a687e2de46b4cb1fcb8acf0419dc6))
* return canceled exit 130 for reads, fail final aborted waits, and clean up procgroup pipes ([#301](https://github.com/mikomiel/pr-guard/issues/301)) ([7b29a5e](https://github.com/mikomiel/pr-guard/commit/7b29a5e61ddd8f78aa99b011713725a3cc8e68e7))
* sanitize check names and reject unsafe workspace paths ([#305](https://github.com/mikomiel/pr-guard/issues/305)) ([566a16e](https://github.com/mikomiel/pr-guard/commit/566a16e5cb014c4ec24eec44480853526325b2d5))
* stop on Forgejo rate limits, degrade reviews errors, and paginate run jobs ([#300](https://github.com/mikomiel/pr-guard/issues/300)) ([80e43f7](https://github.com/mikomiel/pr-guard/commit/80e43f7d199594c1c586e382eb07f8aa5b1abc0c))


### Performance Improvements

* **publish:** reuse Judge verdict in Push to avoid duplicate check passes ([#322](https://github.com/mikomiel/pr-guard/issues/322)) ([c6ddffd](https://github.com/mikomiel/pr-guard/commit/c6ddffda9c86e3c352958f013015d4b66e92708b))
* **store:** add zero-fsync OpenExisting and support 0711 parents ([#317](https://github.com/mikomiel/pr-guard/issues/317)) ([e014e30](https://github.com/mikomiel/pr-guard/commit/e014e30eff68692efa01326a4a06f5d2e2246f59))
* **workspace,cli:** pre-check workspaces, share target fetch, delete landed branches and prune old unstarted workspaces ([#329](https://github.com/mikomiel/pr-guard/issues/329)) ([bf4d46c](https://github.com/mikomiel/pr-guard/commit/bf4d46cfb78b7eb9e14d947ce5895c9bf0adbe34))
* **workspace,hold:** use store.OpenExisting for read-only state opens ([#320](https://github.com/mikomiel/pr-guard/issues/320)) ([5c6a229](https://github.com/mikomiel/pr-guard/commit/5c6a229289bc401d54594ca4c7e4bf2a4bac5a1e))

## [0.11.0](https://github.com/mikomiel/pr-guard/compare/v0.10.0...v0.11.0) (2026-12-27)


### Features

* clean up landed workspaces with one command ([#275](https://github.com/mikomiel/pr-guard/issues/275)) ([58cb2a8](https://github.com/mikomiel/pr-guard/commit/58cb2a8b0e2b0f3c3d0712077057de584d017f75))
* return a file to conflict when an input of its resolution changed ([#278](https://github.com/mikomiel/pr-guard/issues/278)) ([352bf11](https://github.com/mikomiel/pr-guard/commit/352bf11be01e51fefb66b5635c858c82da3f3484))

## [0.10.0](https://github.com/mikomiel/pr-guard/compare/v0.9.0...v0.10.0) (2026-12-27)


### Features

* carry a finished resolution when its inputs have not changed ([#276](https://github.com/mikomiel/pr-guard/issues/276)) ([558b9d2](https://github.com/mikomiel/pr-guard/commit/558b9d2672bee6e7721ce1ec4490d3b86eb152a8))
* complete a held merge with resolve ([#265](https://github.com/mikomiel/pr-guard/issues/265)) ([ed89134](https://github.com/mikomiel/pr-guard/commit/ed89134d87a704f7e37a15f411353b172204d339))
* hold a conflict of refresh and abort it with resolve ([#260](https://github.com/mikomiel/pr-guard/issues/260)) ([807fc9d](https://github.com/mikomiel/pr-guard/commit/807fc9de714473f0053293b72ff8b71f91796796))
* let a command write the commit message and the description ([#254](https://github.com/mikomiel/pr-guard/issues/254)) ([5d3c4f7](https://github.com/mikomiel/pr-guard/commit/5d3c4f77ea42b1e93b3ba36b2a3d9253cbd81f87))
* let retire delete ignored files that can be created again ([#247](https://github.com/mikomiel/pr-guard/issues/247)) ([a7b6bfe](https://github.com/mikomiel/pr-guard/commit/a7b6bfe4d95206c1c7889946579ca6658a019f13))
* let retire delete the remote branch of landed work ([#270](https://github.com/mikomiel/pr-guard/issues/270)) ([44ac122](https://github.com/mikomiel/pr-guard/commit/44ac1223721a80d89591e2ae6eb929729b761112)), refs [#144](https://github.com/mikomiel/pr-guard/issues/144)
* move a held merge without edits to a new target tip ([#271](https://github.com/mikomiel/pr-guard/issues/271)) ([86e0bba](https://github.com/mikomiel/pr-guard/commit/86e0bbac0c3e236457c579612900e5cb53d8c36a))
* offer publish and refresh only with a secret scan choice ([#258](https://github.com/mikomiel/pr-guard/issues/258)) ([87849e3](https://github.com/mikomiel/pr-guard/commit/87849e3f59b36d53142c166cffda0d9b991428cf))
* read a text command from the configuration and run it ([#253](https://github.com/mikomiel/pr-guard/issues/253)) ([469433d](https://github.com/mikomiel/pr-guard/commit/469433d702153c83d7c57575383a9f42add5166b))
* refresh a workspace without a conflict with the built-in backend ([#249](https://github.com/mikomiel/pr-guard/issues/249)) ([09f96ee](https://github.com/mikomiel/pr-guard/commit/09f96ee248548f2e4405fa22ba5d4856c5325b02))
* say refresh for a conflict on Forgejo ([#268](https://github.com/mikomiel/pr-guard/issues/268)) ([3d8875f](https://github.com/mikomiel/pr-guard/commit/3d8875ff1929ec30211e6776155349f6941b3de3))


### Bug Fixes

* leave next_step out while the run of a required check is unread ([#273](https://github.com/mikomiel/pr-guard/issues/273)) ([60f0c4d](https://github.com/mikomiel/pr-guard/commit/60f0c4d483c8fa24e2479cd7fc053579ac107111)), refs [#117](https://github.com/mikomiel/pr-guard/issues/117)
* name a branch at an earlier commit in kept of retire ([#255](https://github.com/mikomiel/pr-guard/issues/255)) ([795a22f](https://github.com/mikomiel/pr-guard/commit/795a22f1a9700f5b6b4be191021e6499c1e73831))
* preview a workspace whose HEAD pr-guard did not make ([#259](https://github.com/mikomiel/pr-guard/issues/259)) ([f54b814](https://github.com/mikomiel/pr-guard/commit/f54b814581d4311cb37699385b7cf000c9ed4578))

## [0.9.0](https://github.com/mikomiel/pr-guard/compare/v0.8.0...v0.9.0) (2026-12-27)


### Features

* ask the maintainer about a required check that never starts ([#241](https://github.com/mikomiel/pr-guard/issues/241)) ([d04e335](https://github.com/mikomiel/pr-guard/commit/d04e33588afec001c81875c8de1d48c53cb68baa))
* give up the work of a workspace with an archive ([#243](https://github.com/mikomiel/pr-guard/issues/243)) ([63bd41a](https://github.com/mikomiel/pr-guard/commit/63bd41a8fd601c3bd6535896ac4340059a5c1b1a))
* place and release a hold with the built-in backend on Forgejo ([#237](https://github.com/mikomiel/pr-guard/issues/237)) ([97f5346](https://github.com/mikomiel/pr-guard/commit/97f534650c69f6934fcaed48b660b17666ce4031))
* report a nested repository in a preview ([#230](https://github.com/mikomiel/pr-guard/issues/230)) ([6263d33](https://github.com/mikomiel/pr-guard/commit/6263d33cb19360603bf8a180b364dc5c0efd1f67))
* retire a workspace with the built-in backend ([#240](https://github.com/mikomiel/pr-guard/issues/240)) ([b7bc37d](https://github.com/mikomiel/pr-guard/commit/b7bc37d7fcaccfc4c46330c2b89904b30b5062aa))


### Bug Fixes

* ignore a run that only the closing of a pull request started ([#239](https://github.com/mikomiel/pr-guard/issues/239)) ([323d162](https://github.com/mikomiel/pr-guard/commit/323d162867c6eefc19c7b738db8edb4b4be78e30))
* keep a write inside the time limit of the adapter ([#238](https://github.com/mikomiel/pr-guard/issues/238)) ([43133c6](https://github.com/mikomiel/pr-guard/commit/43133c61c8ce70e08e5f024174ed75f8fc0c5a09))
* settle an unfinished publication before claim and preview ([#244](https://github.com/mikomiel/pr-guard/issues/244)) ([6ec5157](https://github.com/mikomiel/pr-guard/commit/6ec5157073d753cd2a6e49939333ef79562631dd))

## [0.8.0](https://github.com/mikomiel/pr-guard/compare/v0.7.0...v0.8.0) (2026-12-27)


### Features

* preview the changes of a workspace ([#213](https://github.com/mikomiel/pr-guard/issues/213)) ([60141a7](https://github.com/mikomiel/pr-guard/commit/60141a740db867dfb7b7271acdaed4c2d064180b))
* publish from a workspace ([#221](https://github.com/mikomiel/pr-guard/issues/221)) ([34081ff](https://github.com/mikomiel/pr-guard/commit/34081ff908928d96bea8bc6976fc0655abc83dd4))
* run a program while it holds the workspace lock ([#210](https://github.com/mikomiel/pr-guard/issues/210)) ([fa8232f](https://github.com/mikomiel/pr-guard/commit/fa8232f5ff9d5a6f7400ed5b785537d5250cae9d)), refs [#146](https://github.com/mikomiel/pr-guard/issues/146)
* say what the author should do next on Forgejo ([#211](https://github.com/mikomiel/pr-guard/issues/211)) ([e6eead3](https://github.com/mikomiel/pr-guard/commit/e6eead3277d8d90021bb7f7c232a93f0225d288f))
* say what the author should do next on GitHub ([#217](https://github.com/mikomiel/pr-guard/issues/217)) ([ddf872b](https://github.com/mikomiel/pr-guard/commit/ddf872b1d2262a5d2a7e346cae558d8582ccdb4b))
* show the run and the end of the log of a failed check ([#205](https://github.com/mikomiel/pr-guard/issues/205)) ([d7bba91](https://github.com/mikomiel/pr-guard/commit/d7bba9170cbfcdd54e3421c2cb5db18d34ac56a3))
* tell the backend the name of the MCP client ([#212](https://github.com/mikomiel/pr-guard/issues/212)) ([5b9cd9f](https://github.com/mikomiel/pr-guard/commit/5b9cd9fd5d3621ffe84ff061d240201d00efb794))
* wait for a completed job with the built-in backend on Forgejo ([#224](https://github.com/mikomiel/pr-guard/issues/224)) ([d275bd7](https://github.com/mikomiel/pr-guard/commit/d275bd7e323bf958d3c82f10909768bd93b3eeb1))
* wait until a pull request is settled with the built-in backend ([#223](https://github.com/mikomiel/pr-guard/issues/223)) ([153864e](https://github.com/mikomiel/pr-guard/commit/153864e7179d934320bf2725cf7aafca4eef5818))


### Bug Fixes

* explain a refused push and stop publishing after a closed pull request ([#226](https://github.com/mikomiel/pr-guard/issues/226)) ([7b11127](https://github.com/mikomiel/pr-guard/commit/7b111274441ff3a577c4748664dd077af986cf75))
* stop showing a change request as blocking after the same reviewer answers ([#219](https://github.com/mikomiel/pr-guard/issues/219)) ([cc667a1](https://github.com/mikomiel/pr-guard/commit/cc667a15dd829737727dda47ef0e7101de0d5189))

## [0.7.0](https://github.com/mikomiel/pr-guard/compare/v0.6.0...v0.7.0) (2026-12-26)


### ⚠ BREAKING CHANGES

* require Forgejo 17 and keep its rules in the driver ([#192](https://github.com/mikomiel/pr-guard/issues/192))

### Features

* change the labels of a pull request on Forgejo ([#186](https://github.com/mikomiel/pr-guard/issues/186)) ([8ef4188](https://github.com/mikomiel/pr-guard/commit/8ef4188da8576deecdb2f82ae6c679f1f2651d69))
* create a workspace with the built-in backend ([#203](https://github.com/mikomiel/pr-guard/issues/203)) ([a2550d2](https://github.com/mikomiel/pr-guard/commit/a2550d239b1ad05b722581a8a0377d442120c1e7))
* list and claim workspaces with the built-in backend ([#206](https://github.com/mikomiel/pr-guard/issues/206)) ([37511be](https://github.com/mikomiel/pr-guard/commit/37511be52bd08aa090f9d8b2621f69e6857ee185))
* name the checks of a repository in the configuration ([#190](https://github.com/mikomiel/pr-guard/issues/190)) ([c227a31](https://github.com/mikomiel/pr-guard/commit/c227a317018236cdb435c49b550344a0b339be3f))
* push a commit without force and confirm it by a read ([#191](https://github.com/mikomiel/pr-guard/issues/191)) ([87d7c44](https://github.com/mikomiel/pr-guard/commit/87d7c4424e61c68a22c2e62c66ef1cbdb06a1521)), refs [#133](https://github.com/mikomiel/pr-guard/issues/133)
* read pull requests and checks from GitHub ([#202](https://github.com/mikomiel/pr-guard/issues/202)) ([e3b65dc](https://github.com/mikomiel/pr-guard/commit/e3b65dc371e223376f6714e5f0efca9435e0a517))
* require Forgejo 17 and keep its rules in the driver ([#192](https://github.com/mikomiel/pr-guard/issues/192)) ([f778f90](https://github.com/mikomiel/pr-guard/commit/f778f90215bf924aadb3d8c0ee39fe6d4080e1e4))
* show review findings from GitHub ([#204](https://github.com/mikomiel/pr-guard/issues/204)) ([01869f0](https://github.com/mikomiel/pr-guard/commit/01869f08712659d9beba8434c01c76130fd3fa42))
* show the findings of reviews without secrets ([#197](https://github.com/mikomiel/pr-guard/issues/197)) ([e52b60c](https://github.com/mikomiel/pr-guard/commit/e52b60c9786e28ff3d25efc46d76ecaa39916b03)), refs [#115](https://github.com/mikomiel/pr-guard/issues/115)

## [0.6.0](https://github.com/mikomiel/pr-guard/compare/v0.5.0...v0.6.0) (2026-12-26)


### Features

* **adapter:** expose contract limits in input schemas ([#170](https://github.com/mikomiel/pr-guard/issues/170)) ([2dfc2ef](https://github.com/mikomiel/pr-guard/commit/2dfc2ef09793d543f6c27bea72a061bbf3494347))
* add an example backend that reads GitHub ([#105](https://github.com/mikomiel/pr-guard/issues/105)) ([8862cef](https://github.com/mikomiel/pr-guard/commit/8862cefe310c55c76762fec136251ca54c3cb7b0))
* build a commit from exactly the named files ([#167](https://github.com/mikomiel/pr-guard/issues/167)) ([a894535](https://github.com/mikomiel/pr-guard/commit/a894535ad6adb01f978fca9c2a48ea3d07d9d792))
* check a repository before Git runs in it ([#154](https://github.com/mikomiel/pr-guard/issues/154)) ([9bc0237](https://github.com/mikomiel/pr-guard/commit/9bc02376dbe5b7bf727b2ac7f218639bddbbeb23)), refs [#120](https://github.com/mikomiel/pr-guard/issues/120)
* commit the named files and move HEAD only from the expected commit ([#179](https://github.com/mikomiel/pr-guard/issues/179)) ([61b2bbc](https://github.com/mikomiel/pr-guard/commit/61b2bbc11ef33994f62d0918726c96a23f0f451f))
* compute the snapshot of a workspace ([#162](https://github.com/mikomiel/pr-guard/issues/162)) ([56fbf16](https://github.com/mikomiel/pr-guard/commit/56fbf16550a0476ed12fbee156b3f22f2536579b)), refs [#125](https://github.com/mikomiel/pr-guard/issues/125)
* create a workspace from the target branch ([#187](https://github.com/mikomiel/pr-guard/issues/187)) ([9736e67](https://github.com/mikomiel/pr-guard/commit/9736e67b609ce44db2d63ae4f271f86394e6b5a7))
* create and edit a pull request on Forgejo ([#184](https://github.com/mikomiel/pr-guard/issues/184)) ([5800ce3](https://github.com/mikomiel/pr-guard/commit/5800ce332334e9b6da9fee3b02b2e310bc3bce84))
* decide the results of the checks of a commit ([#177](https://github.com/mikomiel/pr-guard/issues/177)) ([d5bb4c3](https://github.com/mikomiel/pr-guard/commit/d5bb4c36443583f348845fbbba47d625fe0f7dae))
* export the exact objects of new commits for a check ([#165](https://github.com/mikomiel/pr-guard/issues/165)) ([143160d](https://github.com/mikomiel/pr-guard/commit/143160dd16440a46bccb82c766ca0d442cb314ad))
* keep a private clone and fetch the target branch into it ([#182](https://github.com/mikomiel/pr-guard/issues/182)) ([8734c74](https://github.com/mikomiel/pr-guard/commit/8734c74b5e1ce5380b98f1e06d5b7d07a2f5bb08))
* keep records and locks in a state directory ([#168](https://github.com/mikomiel/pr-guard/issues/168)) ([b797338](https://github.com/mikomiel/pr-guard/commit/b797338759dfbab5b05d12766b66d44a303a7455))
* keep untracked and ignored files in every merge ([#163](https://github.com/mikomiel/pr-guard/issues/163)) ([01f945c](https://github.com/mikomiel/pr-guard/commit/01f945c7a1c184fc64d7872cc16b8d6cef078c6e)), refs [#129](https://github.com/mikomiel/pr-guard/issues/129)
* prove that the work of a workspace has landed ([#161](https://github.com/mikomiel/pr-guard/issues/161)) ([5900f16](https://github.com/mikomiel/pr-guard/commit/5900f16765c68ecc0333529bda512102f25f7d7b)), refs [#127](https://github.com/mikomiel/pr-guard/issues/127)
* read a token from a private file or a command ([#174](https://github.com/mikomiel/pr-guard/issues/174)) ([9b213ce](https://github.com/mikomiel/pr-guard/commit/9b213ce083e831cd88fd25dc73ebbbef1a293f16))
* read pull requests and checks from Forgejo ([#181](https://github.com/mikomiel/pr-guard/issues/181)) ([3608fd8](https://github.com/mikomiel/pr-guard/commit/3608fd85375f87cc4461df5802b6a54e556364b3))
* read pull requests and statuses from Forgejo ([#173](https://github.com/mikomiel/pr-guard/issues/173)) ([53f0cd7](https://github.com/mikomiel/pr-guard/commit/53f0cd7e45832eac83fa37ae06c9329ab161a3be))
* read the configuration file and add config check ([#164](https://github.com/mikomiel/pr-guard/issues/164)) ([891b0d6](https://github.com/mikomiel/pr-guard/commit/891b0d6edef95dd147a99100ac731b18c93cb62e))
* read the forge, its token and the required checks from the file ([#176](https://github.com/mikomiel/pr-guard/issues/176)) ([72b2bc7](https://github.com/mikomiel/pr-guard/commit/72b2bc7a684e28628addcfb90f1698a8c40967a6))
* refuse a file with a conflict that is not resolved ([#172](https://github.com/mikomiel/pr-guard/issues/172)) ([5bd5976](https://github.com/mikomiel/pr-guard/commit/5bd5976aece3e4900b9f5fc917bb6f180e28b13d))
* reserve the name of a record for one use ([#185](https://github.com/mikomiel/pr-guard/issues/185)) ([33edc9e](https://github.com/mikomiel/pr-guard/commit/33edc9e37fb757a57c268f991858e6ac64e631c1))
* run a check command of the operator ([#169](https://github.com/mikomiel/pr-guard/issues/169)) ([09a9feb](https://github.com/mikomiel/pr-guard/commit/09a9feb0ec6c75490b0808a16cbb6976f3f54023))
* start a built-in backend with --config ([#158](https://github.com/mikomiel/pr-guard/issues/158)) ([d79e0a5](https://github.com/mikomiel/pr-guard/commit/d79e0a541633d0f0004d8b08785e21f7fac8d2b3))
* start and stop Git with a built environment ([#156](https://github.com/mikomiel/pr-guard/issues/156)) ([8000de1](https://github.com/mikomiel/pr-guard/commit/8000de1da7a2fb623fd2903602ff6cfd50dcf240))


### Bug Fixes

* answer instead of ending when a tool call panics ([#150](https://github.com/mikomiel/pr-guard/issues/150)) ([e0a9282](https://github.com/mikomiel/pr-guard/commit/e0a9282afb7f57ef2d41bae47b89a8c7b061d7be)), refs [#147](https://github.com/mikomiel/pr-guard/issues/147)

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
