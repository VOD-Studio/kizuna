# Changelog

## [0.4.1](https://github.com/VOD-Studio/kizuna/compare/v0.4.0...v0.4.1) (2026-12-30)


### ⚠ BREAKING CHANGES

* **openapi:** 仅将 OpenAPI 封闭枚举改为 x-extensible-enum（HTTP/JSON 线协议向后兼容），避免后续新增内置能力触发误报。
* **test:** 适配接口 GET /bot-functions 的 builtins/approval/delegation 新增 member.invite 枚举值

### 新功能

* **federation:** 新增 member.invite 能力与受控自动守护授权机制 ([860be35](https://github.com/VOD-Studio/kizuna/commit/860be35675aee07dcc722049099215583871238b))


### 问题修复

* **card:** 优化联邦卡片宽度换行与委托开关分组 ([ef25906](https://github.com/VOD-Studio/kizuna/commit/ef25906cd2842919938f9ed7a84838fa5af666d9))
* **card:** 修复撤回状态卡宽度塌缩、字体继承与撤回人展示 ([d5a9aa0](https://github.com/VOD-Studio/kizuna/commit/d5a9aa051ef43b3dba4f23e8d1f052a8826e86b2))
* **store:** 将自动守护迁移编号顺延为 0016 避免与 0015 冲突 ([dcf930d](https://github.com/VOD-Studio/kizuna/commit/dcf930d1f5c9b78653aee9337a261276a0388cb4))
* **test:** 使用 %w 包装自动化测试错误并标明适配接口新增枚举变更 ([86669d8](https://github.com/VOD-Studio/kizuna/commit/86669d8dc0e74a9fb5bcf0b991a55a62c74c7333))


### 维护

* **openapi:** 将内置功能名契约改为可扩展枚举 ([d5e17e9](https://github.com/VOD-Studio/kizuna/commit/d5e17e9c36456f8872aa812b7560ca7275f62304))
* **release:** 修正下一版本号为 0.4.1 ([457f4d3](https://github.com/VOD-Studio/kizuna/commit/457f4d3e1f0a57ad469459fe832c6af7a4e0c96d))

## [0.4.0](https://github.com/VOD-Studio/kizuna/compare/v0.3.0...v0.4.0) (2026-12-29)


### ⚠ BREAKING CHANGES

* **conformance:** adapter/v1 的 LocalUser、ShadowUser、UpsertShadowUserRequest、UserProfilePayload 新增切片字段 Badges，不再支持 Go 结构体直接 == 比较（HTTP/JSON 线协议向后兼容）。

### 新功能

* **federation:** 实现跨站用户站点身份徽标同步与规范化 ([4161eb6](https://github.com/VOD-Studio/kizuna/commit/4161eb6b4938b6de680c09c61f69917a0f64d627))
* **protocol:** 在用户资料契约中新增站点身份徽标字段 ([223830c](https://github.com/VOD-Studio/kizuna/commit/223830c9e1918ca06b64a9d3d83a441504683a17))


### 测试

* **conformance:** 验证影子用户匿名化清空站点身份徽标 ([4eace8d](https://github.com/VOD-Studio/kizuna/commit/4eace8d4d80e1e4765c9a857265f0b5b43c01c4c))

## [0.3.0](https://github.com/VOD-Studio/kizuna/compare/v0.2.2...v0.3.0) (2026-12-28)


### ⚠ BREAKING CHANGES

* **federation:** 按持有站策略审批和交还机器人权限
* **adapter:** 由持有站显式声明机器人可申请的功能

### 新功能

* **adapter:** 由持有站显式声明机器人可申请的功能 ([4885ecb](https://github.com/VOD-Studio/kizuna/commit/4885ecb7c170169044f365e91a904e9b52ba1007))
* **card:** 区分单次审批和发起人确认 ([13e631d](https://github.com/VOD-Studio/kizuna/commit/13e631d2c63febb4d850bf829aebe1f303a0f9fc))
* **federation:** 按持有站策略审批和交还机器人权限 ([f8e5945](https://github.com/VOD-Studio/kizuna/commit/f8e5945edc814134d8bd28527bfb5b0f2991b115))


### 问题修复

* **federation:** 在指令撤回时关闭待答复的操作卡 ([acba7af](https://github.com/VOD-Studio/kizuna/commit/acba7af41586c77a61cb1accb62c079cc851da8d))

## [0.2.2](https://github.com/VOD-Studio/kizuna/compare/v0.2.1...v0.2.2) (2026-12-28)


### 问题修复

* **card:** 在可审批的权限申请卡中补充撤回申请按钮 ([7efce8c](https://github.com/VOD-Studio/kizuna/commit/7efce8c728f7f747ac2e4599cd507c36d1b41344))
* **federation:** 允许房间管理员申请群管并要求撤回消息确认 ([6fc95fb](https://github.com/VOD-Studio/kizuna/commit/6fc95fb4bd08caf63477cd93c02432c92c9647b4))
* **federation:** 提高流式草稿默认字节上限至 48 KiB ([13212e3](https://github.com/VOD-Studio/kizuna/commit/13212e3b933b6bb1d293cf2895615cf8c75c400f))
* **federation:** 放宽群管申请范围、提高草稿上限并补全卡片撤回入口 ([895e031](https://github.com/VOD-Studio/kizuna/commit/895e031e83b0cd826008d780721cb6a26f04b8ff))

## [0.2.1](https://github.com/VOD-Studio/kizuna/compare/v0.2.0...v0.2.1) (2026-12-27)


### 新功能

* **card:** 分开显示授予权限与确认执行 ([d06535a](https://github.com/VOD-Studio/kizuna/commit/d06535a3eba743c94852d18ea2a2f3f6cf622413))
* **grants:** 分开显示授予权限与确认执行 ([fc4b89b](https://github.com/VOD-Studio/kizuna/commit/fc4b89b44ed7c679c781b2500065a51047060593))
* **grants:** 卡片说明会不会接着办原要求 ([b938a61](https://github.com/VOD-Studio/kizuna/commit/b938a616824b0e45173555ca41f2e945d104a78d))


### 问题修复

* **federation:** 站点重启后尽快恢复就绪 ([82fa52b](https://github.com/VOD-Studio/kizuna/commit/82fa52b684a9717a4e5eba495b162214301e99bf))
* **federation:** 站点重启后尽快恢复就绪 ([40d1b4d](https://github.com/VOD-Studio/kizuna/commit/40d1b4d181c24cc5ae5af88fc5c73ebaff9dfa44))

## [0.2.0](https://github.com/VOD-Studio/kizuna/compare/v0.1.4...v0.2.0) (2026-12-27)


### ⚠ BREAKING CHANGES

* **federation:** 移除文本消息的 proposal 字段与 ActionProposal 类型；本地接口 bot-actions 改为 bot-calls，peer-grants 与 bot-grants 的请求和响应格式改变；kizuna grants set 不再接受 --all。

### 新功能

* **federation:** 机器人可以向对方站长申请管理权限 ([4df2cd6](https://github.com/VOD-Studio/kizuna/commit/4df2cd6b0fc64539915cb157bd64011b099981bb))
* **federation:** 机器人获准后按管理员吩咐管理房间 ([0e83bd8](https://github.com/VOD-Studio/kizuna/commit/0e83bd8b4d8c49de99a82d3f338796a8da63e7a5))
* **federation:** 用卡片答复机器人的权限申请与执行确认 ([9ea3bf4](https://github.com/VOD-Studio/kizuna/commit/9ea3bf4d8b8856d21fcbe186529e62a7b27fac11))
* **kizuna-card:** 新增显示机器人申请与确认的网页组件 ([2db6732](https://github.com/VOD-Studio/kizuna/commit/2db67326441c8c0876e4b847ee4476ea6bf1a796))
* **protocol:** 定义机器人权限申请 ([a0bfbb2](https://github.com/VOD-Studio/kizuna/commit/a0bfbb2fc0f5ebc54f66acf7abd1d96093757917))

## [0.1.4](https://github.com/VOD-Studio/kizuna/compare/v0.1.3...v0.1.4) (2026-12-24)


### 新功能

* **federation:** 支持查询远端机器人的命令 ([18e1bf5](https://github.com/VOD-Studio/kizuna/commit/18e1bf523b40f2a7935d43fdd5da998252931ea9))
* **federation:** 支持查询远端机器人的命令 ([1763ec6](https://github.com/VOD-Studio/kizuna/commit/1763ec65860f2c0523c57800587c7f8eed0d5dcd))

## [0.1.3](https://github.com/VOD-Studio/kizuna/compare/v0.1.2...v0.1.3) (2026-12-24)


### 新功能

* **adapter:** 新增入群申请与审批契约 ([68ef56b](https://github.com/VOD-Studio/kizuna/commit/68ef56ba0dedfbe3aba801181978b7475d01697b))
* **adapter:** 新增归属移交与续建契约 ([d51aa3a](https://github.com/VOD-Studio/kizuna/commit/d51aa3a801195c91dc2189a564d1325a76412d3d))
* **adapter:** 新增房间目录契约 ([c318918](https://github.com/VOD-Studio/kizuna/commit/c3189182d678f2f64f685e602971abc01e0da9e2))
* **adapter:** 新增房间置顶列表快照契约 ([b72082b](https://github.com/VOD-Studio/kizuna/commit/b72082b0fd9ec730d39972360856a8743800e76c))
* **adapter:** 明确公开加入的事件与代写契约 ([44cf848](https://github.com/VOD-Studio/kizuna/commit/44cf84844a260a6e59eb6e0a6a54740250d35ff8))
* **federation:** 完成 v1 扩展路线的剩余能力 ([ccc3255](https://github.com/VOD-Studio/kizuna/commit/ccc3255435238ae96476c8206299097984a07682))
* **federation:** 定序并同步房间置顶列表 ([7cea167](https://github.com/VOD-Studio/kizuna/commit/7cea16777d030fda344ed3c6da806c8a79f44445)), closes [#29](https://github.com/VOD-Studio/kizuna/issues/29)
* **federation:** 实现房间归属移交 ([911b158](https://github.com/VOD-Studio/kizuna/commit/911b1588c0ac566007236811a0b0bf69169fa7aa)), closes [#36](https://github.com/VOD-Studio/kizuna/issues/36)
* **federation:** 实现续建房间与墓碑 ([efd09c1](https://github.com/VOD-Studio/kizuna/commit/efd09c13940d64ee35363265962ed6c67d8a9edd)), closes [#37](https://github.com/VOD-Studio/kizuna/issues/37)
* **federation:** 支持入群申请与站点审批 ([8fddb0e](https://github.com/VOD-Studio/kizuna/commit/8fddb0ecd5f887190d9e31d1edd51ce7193b30b8)), closes [#33](https://github.com/VOD-Studio/kizuna/issues/33)
* **federation:** 支持对接申请与运维审批 ([ed490e0](https://github.com/VOD-Studio/kizuna/commit/ed490e0e2ae8afa1ff6e9c8d4f014a5f74bae38a)), closes [#35](https://github.com/VOD-Studio/kizuna/issues/35)
* **federation:** 支持查询对端房间目录 ([5d10437](https://github.com/VOD-Studio/kizuna/commit/5d1043782680c51d6320a660976e7e265520f0d8)), closes [#34](https://github.com/VOD-Studio/kizuna/issues/34)
* **federation:** 支持白名单站点用户直接加入公开房间 ([9aef085](https://github.com/VOD-Studio/kizuna/commit/9aef08590dec5c519d510b9b1ffa4bab68fb0aa3)), closes [#32](https://github.com/VOD-Studio/kizuna/issues/32)
* **federation:** 支持镜像方批量提交待定序事件 ([02c7260](https://github.com/VOD-Studio/kizuna/commit/02c7260f2029320649549f2caa96a4f79c0a0844))


### 性能优化

* **federation:** 投递按对端合并房间并流水线发送 ([63ed647](https://github.com/VOD-Studio/kizuna/commit/63ed647ccdc0bc3ef89fdae19cba72af86dc5678))
* **s2s:** 防重放 nonce 改由内存分桶集合记录 ([b658331](https://github.com/VOD-Studio/kizuna/commit/b658331de46f0cba4089b97c55c2690f9ed20af5))
* **store:** 合并并发写入落盘并拆分只读连接池 ([28e3d8a](https://github.com/VOD-Studio/kizuna/commit/28e3d8a97a065bbd0f1ebde3e01cb361f2c39152))
* **store:** 缓存连接内的预编译语句 ([2611980](https://github.com/VOD-Studio/kizuna/commit/2611980aa25396089a905b09e6224c80968bf5d1))

## [0.1.2](https://github.com/VOD-Studio/kizuna/compare/v0.1.1...v0.1.2) (2026-12-24)


### 新功能

* **conformance:** 补充内容拒绝回调与文件语音媒体验收用例 ([0b5eac4](https://github.com/VOD-Studio/kizuna/commit/0b5eac48003e1b955298a2bb226bfe1aec7cb43c))
* **conformance:** 补充房间状态快照与机器人标识验收用例 ([10bfcd8](https://github.com/VOD-Studio/kizuna/commit/10bfcd81720b3e1ded3efc90652b5fb70c94211f))
* **conformance:** 补充提及、流式草稿、转发与话题线程验收用例 ([1fd4384](https://github.com/VOD-Studio/kizuna/commit/1fd4384898c12103372bfd8f6341a984b291c9b1))
* **contract:** 扩展上限拒绝通知与文件语音媒体契约 ([7b73cbd](https://github.com/VOD-Studio/kizuna/commit/7b73cbd20ae1d1df36fd5bcd6b542ac34419a774))
* **contract:** 扩展房间状态快照、准入策略与机器人标识契约 ([76a03a9](https://github.com/VOD-Studio/kizuna/commit/76a03a91815e1deb4976b7aaed94203ee8b57be1))
* **contract:** 扩展结构化提及、流式草稿、转发与话题线程契约 ([cc827ba](https://github.com/VOD-Studio/kizuna/commit/cc827ba3300f59a58e797d0013039f69bf64533d))
* **federation:** 实现 v1 扩展路线首批核心能力与安全媒体 ([bd7b035](https://github.com/VOD-Studio/kizuna/commit/bd7b035c0272f375666c036511eae039eb9a8652))
* **federation:** 实现内容上限、分组限流与文件语音安全媒体 ([71881e2](https://github.com/VOD-Studio/kizuna/commit/71881e2e0868e9223a9c0fd69b9795b03764a57d))
* **federation:** 实现房间状态快照路径、群资料同步与机器人准入 ([76c121b](https://github.com/VOD-Studio/kizuna/commit/76c121b6ca9ec8834221dfbd1e51cb574e768e2f))
* **federation:** 实现结构化提及、流式草稿、转发与话题线程 ([723f120](https://github.com/VOD-Studio/kizuna/commit/723f120b14739a74e037c7a213a925ef87cc48fa))

## [0.1.1](https://github.com/VOD-Studio/kizuna/compare/v0.1.0...v0.1.1) (2026-12-13)


### 新功能

* **conformance:** 补充多图、图片反应与 Range 媒体验收 ([5dc1d8d](https://github.com/VOD-Studio/kizuna/commit/5dc1d8dcab8977dfe547ad5f20586e40c7c3f994))
* **contract:** 扩展 v1 流式媒体、头像标识与图片表情反应契约 ([f483c33](https://github.com/VOD-Studio/kizuna/commit/f483c33bd51d6d78a2087002035b002ae74b56af))
* **federation:** 实现图片表情反应及影子用户资料刷新 ([367c282](https://github.com/VOD-Studio/kizuna/commit/367c282f64f410086cf769b224b8b89412211e71))
* **media:** 实现磁盘流式缓存、Range 透传与 Bearer 鉴权 ([5916fa8](https://github.com/VOD-Studio/kizuna/commit/5916fa8e98e933ea42a6cae6be729ee147dfc0c4))
* 支持磁盘流式媒体代理、资料定时刷新与图片表情反应 ([bd66cd3](https://github.com/VOD-Studio/kizuna/commit/bd66cd328d4812b39298957e3b5bb591ace1bafc))

## 0.1.0 (2026-12-11)


### 新功能

* **adapter:** 为发件箱 payload 定义类型化契约 ([c2c75eb](https://github.com/VOD-Studio/kizuna/commit/c2c75ebf5547e36c295e617588159922d13b934b))
* **adapter:** 定义 v1 适配接口契约 ([17fd89c](https://github.com/VOD-Studio/kizuna/commit/17fd89cf7ec8b2e586592de53c870b618c671d0c))
* **adapter:** 新增联邦房间映射分页查询契约 ([b859afd](https://github.com/VOD-Studio/kizuna/commit/b859afd507cfc338351ef0c35218c3ef73c2d44f))
* **cli:** 新增 serve、keys 与边车控制子命令 ([b37d9e1](https://github.com/VOD-Studio/kizuna/commit/b37d9e1d781b841464f5fc4490c9e0e7eae14496))
* **conformance:** 实现一致性测试套件与参考站点 ([18dec1e](https://github.com/VOD-Studio/kizuna/commit/18dec1e2aef8009dc80787fdf0ac8674d3c68a15))
* **conformance:** 新增 P2/P3/P4 一致性用例并完善参考站点 ([a7ef92a](https://github.com/VOD-Studio/kizuna/commit/a7ef92a6b2bf5b2c89d4df38b11f46c57165c0aa))
* **conformance:** 新增成员变更与映射重建用例 ([5ebcdfc](https://github.com/VOD-Studio/kizuna/commit/5ebcdfc623c6f9625a574a3a701e9c73b2e7c835))
* **contract:** 补充富消息、私聊、媒体与治理契约定义 ([8637cba](https://github.com/VOD-Studio/kizuna/commit/8637cba45ca728c612670c03b046607eeecbecb0))
* **federation:** 实现富消息、跨站私聊、状态同步与治理能力 ([15d8533](https://github.com/VOD-Studio/kizuna/commit/15d8533ef12c2ef6f500fdffa6d47f171319ce76))
* **federation:** 实现联邦引擎 ([ee4a932](https://github.com/VOD-Studio/kizuna/commit/ee4a932c047c5f896ce75d6f2529a6ce83acd7c2))
* **httpsig:** 实现 RFC 9421 签名子集与 RFC 9530 摘要 ([52d6fc8](https://github.com/VOD-Studio/kizuna/commit/52d6fc890975e9c08bf2adc09e73845ceb167a11))
* **keys:** 新增 Ed25519 密钥集与三阶段轮换 ([3a15382](https://github.com/VOD-Studio/kizuna/commit/3a1538290166b9d2aa831b8d46455e8c5716efff))
* **media:** 实现边车媒体代理与富消息治理存储迁移 ([f5417af](https://github.com/VOD-Studio/kizuna/commit/f5417af5797fccfcf61902ab9744bb53933a3ef0))
* **ops:** 新增管理接口、Prometheus 指标、运维 CLI 与端到端验收 ([9469998](https://github.com/VOD-Studio/kizuna/commit/946999839df47678a5bb8186129acf23da325895))
* **protocol:** 定义服务器间协议 v1 数据结构与错误码 ([63a2719](https://github.com/VOD-Studio/kizuna/commit/63a2719aedf718bcd19eb4899bcd5f253142a564))
* **protocol:** 确立 v1 联邦协议契约与一致性测试套件 ([dd0bcba](https://github.com/VOD-Studio/kizuna/commit/dd0bcba321041052922c1abba4d47ca229967dac))
* **s2s:** 实现服务器间协议的签名传输层 ([71a0ba2](https://github.com/VOD-Studio/kizuna/commit/71a0ba28967c77b6a2fb09fa9557516f93aaf3c5))
* **sidecar:** 实现边车核心（P1） ([a5293db](https://github.com/VOD-Studio/kizuna/commit/a5293dba9ad814dd38ad71d97a91d9111e8c8982))
* **sidecar:** 支持富消息、跨站私聊与联邦治理 ([69d2e01](https://github.com/VOD-Studio/kizuna/commit/69d2e013c3ac43dda47907758cd2f186c6f19303))
* **sidecar:** 新增联邦 ID 工具与配置加载 ([bc8c86f](https://github.com/VOD-Studio/kizuna/commit/bc8c86fce1664212483ae0d3afc18d9ec91f1d35))
* **sidecar:** 装配边车并提供本地控制接口 ([103defc](https://github.com/VOD-Studio/kizuna/commit/103defc02240df44687d8b241472707e808a9beb))
* **site:** 新增站点适配接口的类型化客户端 ([27f3e58](https://github.com/VOD-Studio/kizuna/commit/27f3e5817195c1bb805760875f5a7acc519cb33c))
* **store:** 新增 SQLite 存储与嵌入式迁移 ([0b4265d](https://github.com/VOD-Studio/kizuna/commit/0b4265d6382a16b7e41e1cf395cc0f7e8ed8f725))


### 问题修复

* **conformance:** 加固一致性测试套件状态检测 ([4badc89](https://github.com/VOD-Studio/kizuna/commit/4badc899ac1fba78ce4a7e257bc496d38e66da5d))
* **federation:** 拒绝邀请白名单外服务器的用户 ([4cefc24](https://github.com/VOD-Studio/kizuna/commit/4cefc2422f5080884d47415501bcd8b4c7daad86))
* **federation:** 收敛投票归属、自动截止、屏蔽指标与退出窗口 ([502ec53](https://github.com/VOD-Studio/kizuna/commit/502ec539ad112955d65c367ddc2295ceca1568e7))
* **store:** 重复事件按事件 ID 判定 ([3564017](https://github.com/VOD-Studio/kizuna/commit/35640178a3d20a16ad4cc6d63537ecadb9b95208))
