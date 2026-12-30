# hum 错误码表（v0.1 草稿）

这份是 hum 接口返回的全部错误码。代码里的真源是 `internal/apierr/codes.go`，`api/openapi.yaml` 的 `ErrorCode` 里也列了同一份，三处要保持一致（建议在 `internal/api` 里写一个测试，检查三处的码一个不差）。

来源：方案第 7.12 节（写入那一节的错误表）和第 9.7 节（接口那一节的错误表）。两节的名字有几处不一样，这里按第 9 节的名字统一，对照表在最后，取舍理由见 `DECISIONS.md` 的 D5。

## 一、错误长什么样

所有错误都是同一个形状：

```json
{
  "error": {
    "code": "PATH_FORBIDDEN",
    "message": "key k_01JF... cannot write /hum/src/main.go",
    "next": ["hum key show"],
    "details": { "path": "/hum/src/main.go", "need": "write", "key_paths": ["/hum/docs/"] },
    "request_id": "req_01JF...",
    "retryable": false
  }
}
```

- `code`：错误码，全大写加下划线（UPPER_SNAKE），发出去以后意思永远不改。
- `message`：给人看的英文说明，会改，程序不要解析它。
- `next`：下一步能照抄的命令，尖括号里的占位符服务端已经填好。agent 读到错误先看这一栏。
- `details`：每个码自己的结构化信息，没有就是 `{}`。各码的形状见下表「details」一列，接口文件里有对应的 schema。
- `request_id`：和响应头 `X-Request-Id` 一样，报问题时带上。
- `retryable`：`true` 表示原样重发（带同一个幂等键）是安全的。

这四个字段 `code`、`message`、`next`、`details` 一定有；`request_id`、`retryable` 是附加的，老客户端可以不认。

**新码怎么处理**：v1 里会加新码。客户端遇到不认识的码，按 HTTP 状态处理：429 和 503 退避后用同一个幂等键重发；其它 4xx 不重发；5xx 当内部错误。

## 二、命令行退出码

`hum` 命令行把每个错误码映射成一个退出码，agent 只看退出码就知道该干什么（第 9.10 节）：

| 退出码 | 意思 | 该怎么办 |
|---|---|---|
| 0 | 成功 | |
| 1 | 内部错误、没归类的错 | 带 request_id 报问题 |
| 2 | 参数不对，或者请求本身要改 | 改命令再试，别原样重发 |
| 3 | 身份或权限问题 | 别重试，找人发钥匙或改范围 |
| 4 | 冲突、看到的内容过期 | 照 `next` 重新读、同步、解决冲突 |
| 5 | 东西不存在或已关闭 | 换目标，或恢复草稿 |
| 6 | 可以原样重发 | 命令行已经自动重试过 3 次（初值）；再跑同一条命令，幂等键不变 |
| 7 | 在等人或等状态变化 | 别重试，等别人动作 |

## 三、v0.1 会返回的码（32 个）

另外提一句：**合入时内容和主线完全一样不是错误**。草稿里每个文件都和主线当前版本一样时，不出新版本，回 200，响应里 `unchanged: true`、`seq` 是当前版本号（方案第 7.14 节，见 DECISIONS D29）。

「幂等键」指写请求头里的 `Idempotency-Key`，同一个键重发只生效一次（第 7.7 节）。「草稿」是一次改动的工作区，合入前别人看不到（第 7 节）。「基线」是草稿开始时对着的主线版本。

| 码 | HTTP | 退出码 | 什么时候出 | 下一步命令（`next`） | details | v0.1 |
|---|---|---|---|---|---|---|
| `INVALID_ARGUMENT` | 400 | 2 | 参数缺了、格式不对、取值不认（比如 v0.1 不认的版本名 `main-green`；v0.2 起 `tag/*`、`release/*` 仍不认）；v0.2 起报验证证据时 `view_hash` 和服务端算的对不上（`field: view_hash`）、`watch` 跨了仓；不带路径的地方只写 `main-green`、或路径跨仓时用 `main-green`（D44）；合入的草稿里 `.hum/merge.yaml` 写错了（比如保留策略两个数都没写、数字小于 1、路径模式写错）；v0.2 起合入的草稿里 `.hum/policy.yaml` 写错了（级别名不认识、子目录级别比上级低、`agent_read: labels` 没给标签）；签钥匙时 `max_level` 超过配置里最高的一档；v0.2 起分片上传：`uploads:start` 的大小不到 100 MB（改用 PUT）、签地址时片号超出范围、`complete` 时有分片大小不对（重传那几片）、对不在合适状态的上传签地址、`complete` 或放弃（见 DECISIONS D46） | `hum <命令> --help` | `{}` 或 `{field}`；配置写错时是 `ConfigInvalidDetails`：`file`、`line`、`field`、`reason`（`policy.yaml` 多三个 `reason`：`unknown_level`、`below_parent_level`、`missing_labels`）。v0.2 起 `bad_value` 还用在：策略的仓名不合法、同一个仓有两份策略、规则前缀不规范或不以 `/` 结尾、前缀在仓外、同一份策略里前缀重复、`agent_read` 取值不认识；`unknown_level` 还用在：部署级别配置的默认级别不在配置的级别里，这时 `file` 为空、`field` 是 `default`。分片上传状态不对时是 `UploadStateDetails`：`upload_id`、`state`、`void_reason`、`expires_at` | 是 |
| `INVALID_PATH` | 400 | 2 | 路径不合规：有 `..`、`.`、空段、控制字符、反斜杠、超长、保留名，或者不在任何仓下面 | `hum help paths` | `InvalidPathDetails`：`path`、`reason` | 是 |
| `IDEM_KEY_REQUIRED` | 400 | 2 | 写请求没带幂等键 | `hum <命令>`（命令行会自己带） | `{}` | 是 |
| `UNAUTHENTICATED` | 401 | 3 | 没带钥匙、钥匙不对、已吊销 | `export HUM_KEY=<钥匙>`；`hum auth set --key-file <文件>` | `{}` | 是 |
| `KEY_EXPIRED` | 401 | 3 | 钥匙过期（会话钥匙最常见） | 让发钥匙的人重新 `hum key create …`；v0.5 起 OIDC 登录换来的钥匙（`source: oidc`）：`hum login` | `{key_id, expired_at}` | 是 |
| `PATH_FORBIDDEN` | 403 | 3 | 钥匙的路径范围不包括这个路径。验收第 10 条要的就是它。v0.2 起还有：路径范围包括，但路径的级别高于钥匙的 `max_level`、或会话钥匙不满足目录的 agent 条件，且这一档不隐藏；写入时隐藏的档也回它；签钥匙时 `max_level` 高于自己的（带 admin 的除外）；导出时仓里有路径高于 `export_max_level`。路径范围不包括时一律回它，不论级别（见 DECISIONS D43） | `hum key show` | `PathForbiddenDetails`：`path`、`need`、`key_id`、`key_paths`；v0.2 起级别不够且这一档不隐藏时另带 `need_level`、`path_level`（整数，名字查 `GET /levels`）；`need` 仍是操作名（read/write/issue） | 是 |
| `OP_FORBIDDEN` | 403 | 3 | 钥匙没有这个操作（比如只有 read 去写）；v0.1 里改了 `.hum/merge.yaml` 保留策略那一段的草稿，合入要带 admin 的钥匙（见 DECISIONS D30）；v0.2 起改了 `.hum/policy.yaml` 编译结果的草稿同样要 admin；签子钥匙时 `labels` 不是自己 labels 的子集也要 admin（D43）；v0.4 起构建钥匙给签发时绑定的修订或版本以外的对象报验证证据（D44）；v0.3 起草稿主人用自己的钥匙（包括自己签出的会话钥匙）批自己的草稿也回这个码（`need: review`，D52） | `hum key show` | `PathForbiddenDetails`：`need`、`key_ops` | 是 |
| `MERGE_NOT_ALLOWED` | 403 | 3 | 钥匙有 write 没有 merge，却去合入。草稿状态不变 | 让有 merge 的人跑 `hum submit <草稿> --rev <版本>` | `PathForbiddenDetails` | 是 |
| `NOT_FOUND` | 404 | 5 | 路径、版本、草稿、变更、钥匙、任务、仓不存在；v0.2 起某个仓的绿线还没推进过时按它读或开草稿（`{kind: pointer, id: main-green/<仓>}`，D44）。v0.2 起：钥匙路径范围包括、但级别或 agent 条件不过的路径，如果这一档是隐藏的（`conceal`），读的时候也回它，和真的不存在一模一样，不带 details（见 DECISIONS D43） | `hum ls <上级目录>`；`hum draft list` | `{}` 或 `{kind, id}`；隐藏级别时是 `{}` | 是 |
| `ALREADY_EXISTS` | 409 | 5 | 建仓重名；仓已经导入过；v0.3 起 `POST /keys` 的 `agent_session` 已经被另一个主体的钥匙用了（D51）；v0.5 起 `POST /keys` 带 `oidc` 时这个主体已经有一把没吊销、没过期的登录模板钥匙（每人一把，D56；同一个幂等键重试不回它，按重放回 `SECRET_NOT_REPLAYABLE`） | `hum repo list`；会话钥匙重名时换一个会话 id；登录模板重了：`hum key revoke <id>` 后再登记 | `{kind, id}`；会话 id 重名时是 `{kind: agent_session, id}`，`id` 是请求里的那个，不说另一个主体是谁（v0.3）；登录模板重了是 `{kind: oidc_template, id}`，`id` 是已有的那把钥匙（v0.5） | 是（新加） |
| `BASE_MISMATCH` | 409 | 4 | 写入时带的 `base_blob` 和草稿里这个文件现在的内容不一样：你改的是旧内容 | `hum cat <路径> --ref draft/<草稿>`；`hum sync <草稿>` | `BaseMismatchDetails`：每个路径的 `expected`、`actual` | 是 |
| `BASE_TOO_OLD` | 409 | 4 | 基线落后主线太多。门槛没定，v0.1 默认不开（见 D10） | `hum sync <草稿>`；`hum submit <草稿>` | `{base_seq, head_seq, limit}` | 是（默认关） |
| `MERGE_CONFLICT` | 409 | 4 | 合入或同步时有文件三方合并合不上。验收第 7 条 | `hum conflicts <草稿>`；`hum sync <草稿>`；`hum resolve <草稿> <路径> --take draft\|target\|file` | `ConflictDetails`（见第五节） | 是 |
| `CONFLICT_UNRESOLVED` | 409 | 4 | 草稿里还有没解决的冲突，又去写同一个文件或去合入 | `hum conflicts <草稿>`；`hum resolve …` | `{paths}` | 是 |
| `CASE_COLLISION` | 409 | 4 | 两个路径只差大小写（或 Unicode 折叠后一样），在同一目录撞名 | `hum conflicts <草稿>`；`hum resolve <草稿> <路径> --take target` | `CollisionDetails`：`path`、`other_path`（写进草稿时；合入时放在 `ConflictDetails` 里） | 是 |
| `FILE_DIR_CONFLICT` | 409 | 4 | 一边把 `a` 当文件，另一边把 `a/` 当目录 | 同上 | `CollisionDetails`：`path`、`other_path` | 是 |
| `REF_MOVED` | 409 | 6 | 合入时主线被别人抢先推进，服务端自己重试 5 次（初值）还是没抢到 | `hum submit <草稿>`（同一个幂等键） | `RefMovedDetails`：`ref`、`attempts`、`head_seq` | 是 |
| `DRAFT_CLOSED` | 409 | 5 | 草稿已合入、已放弃或已过期，不能再写 | `hum draft show <草稿>`；`hum draft restore <草稿>`；`hum draft new …` | `DraftClosedDetails`：`state`、`merged_seq`、`restore_until` | 是 |
| `STACK_NOT_READY` | 409 | 7 | 叠在下面的草稿还没合入，上面的不能合；或下面的有更新还没跟上 | `hum draft show <下层草稿>`；`hum submit <下层草稿>` | `StackDetails`：`draft_id`、`stacked_on`（下层草稿）、`below`（下层草稿的状态） | 是 |
| `IDEM_IN_PROGRESS` | 409 | 6 | 同一个幂等键的上一个请求还在处理，响应头带 `Retry-After` | 等 `Retry-After` 秒后原样重发 | `{}` | 是 |
| `SECRET_NOT_REPLAYABLE` | 409 | 2 | 建钥匙（`POST /keys`）或建推送地址（`POST /webhooks`）的请求已经成功过一次，又用同一个幂等键、同样的请求体重发。明文（钥匙明文、签名密钥）只在第一次的响应里给，幂等记录里不存，重放拿不回来，所以不回当时的 201，回这个码；不会再建第二个（见 DECISIONS D40） | 钥匙：`hum key revoke <key_id>`；推送地址：`hum webhook rm <webhook_id>`；然后重新创建（命令行会换新的幂等键） | 钥匙：`{key_id}`；推送地址：`{webhook_id}`。是第一次建出来的那一个 | 是（新加） |
| `REV_MISMATCH` | 412 | 4 | 请求里的 `expected_rev` 不是草稿当前版本：另一个进程先写了 | `hum draft show <草稿>` | `RevMismatchDetails`：`expected`、`current` | 是 |
| `TOO_LARGE` | 413 | 2 | 一次写入超过上限：内联内容超 1 MB、单次 PUT 上传超 100 MB（更大的走分片上传）、v0.2 起分片上传的文件超 2 GiB、一批超 1000 个文件（都是初值）；整个请求体超过服务端上限（humd 默认 32 MiB）也是它 | 拆小再写 | `{limit, actual}`；请求体上限只有 `{limit}` | 是 |
| `IDEM_KEY_REUSED` | 422 | 2 | 同一个幂等键配了不同的请求体，是客户端的毛病 | 换一个新键（并报问题） | `{}` | 是 |
| `BLOB_MISSING` | 422 | 4 | 写入引用的内容没有上传到这个草稿；v0.2 起分片上传 `complete` 时存储里还缺分片也回它（补传那几片，换个幂等键再 `complete`） | `hum write <路径> --draft <草稿>`（会补传） | `BlobMissingDetails`：`missing[]`（每项 `path`、`sha256`、`size`；内容还在分片上传里没校验完时多带 `upload_id`、`state`，传完或等校验就行，不用重传）；缺分片时是 `upload_id`、`missing_parts` | 是 |
| `HASH_MISMATCH` | 422 | 6 | 上传的内容算出来的哈希和地址里的不一样，传坏了 | 重新上传 | `HashMismatchDetails`：`expected`、`actual`、`size`（收到的字节数） | 是 |
| `NOT_TEXT` | 422 | 2 | 对二进制文件按行读 | `hum cat <路径>`（不带 `--lines`） | `{path}` | 是 |
| `OUT_OF_DRAFT_SCOPE` | 422 | 3 | 写的路径不在开草稿时声明的范围里 | `hum draft scope <草稿> --add <路径>` | `ScopeDetails`：`paths`、`scope` | 是 |
| `FROZEN` | 423 | 7 | 线被冻结（v0.1 只有导入期间会冻结 `legacy/<仓>`）。v0.2 起还有：草稿是 `POST /commit` 还在进行中的临时草稿，只有那次提交自己能写，别人（包括建它的钥匙、管理员）经草稿接口交改动、上传、改范围、同步、解决冲突、合入、放弃、恢复，或在它上面叠草稿，都回它，草稿不动（D45） | `hum refs`；临时草稿时是 `hum draft show <草稿>` | `{ref, reason}`；临时草稿时 `ref` 是 `draft/<草稿>` | 是 |
| `RATE_LIMITED` | 429 | 6 | 请求太快，响应头带 `Retry-After` 和 `RateLimit-*` | 等一会儿原样重发 | `{}` | 是 |
| `INTERNAL` | 500 | 1 | 服务端出错 | 带 request_id 报问题；写请求可以用同一个幂等键重发一次 | `{}` | 是 |
| `UNAVAILABLE` | 503 | 6 | 数据库切换、对象存储出错等临时问题；部署没开的功能（事件、推送地址、git 导入导出）也回它（09 9.7） | 退避后原样重发 | `{}` | 是 |

说明：

- `hum resolve --take file` 是命令行的写法，意思是「用我本地这个文件的内容」，到接口上是 `take: content`。接口里冲突的三方一律叫 `base`（共同祖先）、`target`（要合进去的那一边）、`draft`（草稿自己），不用 ours/theirs，见 D9。
- `RATE_LIMITED`、`UNAVAILABLE`、`REF_MOVED`、`IDEM_IN_PROGRESS`、`HASH_MISMATCH`、`INTERNAL` 标了可以原样重发；其中 `INTERNAL` 只建议重发一次。
- `MERGE_NOT_ALLOWED` 在 v0.1 只是拒绝，草稿不变；第 7.1 节写的「转成待评审」要等 v0.2 做评审时再加，见 D11。
- `POST /commit`（v0.2，D45）不加新码。合不上时 `MERGE_CONFLICT` 的 details 另带 `draft_state`：`conflicted`（默认留着临时草稿，`next` 照常是 `hum conflicts`、`hum sync`）或 `abandoned`（`on_conflict: abandon`，`next` 是 `hum draft restore <草稿>`）。带 `new_blob` 回 422 `BLOB_MISSING`：临时草稿在请求之前不存在，没有上传过的内容（D41），大文件走开草稿 → 上传 → 交改动 → 合入。带 `resolve: true` 回 400 `INVALID_ARGUMENT`。路径里没有草稿，所以这几个码的 `next` 不用草稿接口的默认值：`BASE_MISMATCH` 是 `hum cat <路径>`、`hum commit …  # 重新读过再发，换一个幂等键`（临时草稿已经放弃了）；`BLOB_MISSING` 是开草稿、`hum write`、`hum submit`；`REF_MOVED` 是 `hum commit …  # same idempotency key`（临时草稿还在进行中，经草稿接口 `hum submit` 会回 `FROZEN`）。没有 merge 的钥匙回 403 `MERGE_NOT_ALLOWED`，什么都不建。不回 412 `REV_MISMATCH`：另一个带同一个幂等键的请求接手了临时草稿时回 `IDEM_IN_PROGRESS`，用同一个键重发就拿到那次的结果。提交还在进行中时，别人经草稿接口改这个临时草稿回 423 `FROZEN`（不用 `DRAFT_CLOSED`：草稿没关；不用 `OP_FORBIDDEN`：换钥匙也没用；423 加退出码 7 正好是「等状态变化」），草稿离开这次提交（留下冲突交给主人）以后照常能写。
- 分片上传（v0.2，D46）不加新码：大小不对、状态不对用 `INVALID_ARGUMENT`，缺分片用 `BLOB_MISSING`，超过 2 GiB 用 `TOO_LARGE`，读回校验没过的上传在 `GET /drafts/{id}/uploads/{upload}` 里带 `error.code = HASH_MISMATCH`，部署的对象存储不支持分片用 `UNAVAILABLE`。
- 保密级别（v0.2，D43）不加新码，只用 `PATH_FORBIDDEN`、`NOT_FOUND`、`OP_FORBIDDEN`、`INVALID_ARGUMENT`、`REF_MOVED`。合入预检之后策略被另一次合入改了，回 `REF_MOVED`，用同一个幂等键重发即可。
- `SECRET_NOT_REPLAYABLE` 是「同一个键、同样的请求体回当时的结果」的例外（第 9.6 节）：响应里带明文的两个创建接口，幂等记录只存去掉明文的结果，重放回 409 和第一次建出来的编号，好让调用方吊销或删掉它再重新建。重放时响应头一样带 `Idempotent-Replayed: true`。

## 四、v0.1 定、v0.2 开始返回的码

「保留策略」指在仓的 `.hum/merge.yaml` 里给某些路径配「只保留最近几版」，更早版本的内容会被后台作业回收（方案第 6.13 节）。v0.1 只做配置、建表、导出时跳过，所以这个码 v0.1 不会出现。v0.2 加回收作业（部署默认关，`HUM_RETENTION=on` 才开），开了以后返回这个码（见 DECISIONS D42）。

| 码 | HTTP | 退出码 | 什么时候出 | 下一步命令（`next`） | details | v0.1 |
|---|---|---|---|---|---|---|
| `VERSION_PRUNED` | 410 | 5 | 读一个配了保留策略的路径的旧版本，而这一版已经被回收作业回收了（第 8.6 节）。批量读、列目录、看历史、比差异时不让整个请求失败，只在那几个文件上标出来。另外两种情况也回它：读已关闭草稿某个修订（`draft/<草稿>@rN`）时内容已被回收；草稿写入时基线视图里这个路径已被回收（显式旧基线的草稿和回收作业同时发生时），或 copy 的源版本已被回收 | 主线上：`hum cat <路径> --ref <最早还能读的版本>`；`hum log <路径>`。草稿修订：`hum draft show <草稿>`；`hum log <路径>`。草稿写入：`hum sync <草稿>` | `VersionPrunedDetails`：一定有 `path`、`version`；主线上还有 `pruned`（被回收的那一段 `from`、`to`、`changes`）、`oldest_kept`（这个路径在主线上最早还能读的版本，和 `GET /retention` 一致）、`rule`（哪条策略）。草稿修订的内容没有对应的回收段，只有 `path`、`version` | 否（v0.2 发） |

为什么是 410 不是 404：404 的意思是「这里没有」，agent 会以为路径写错了去别处找；410 的意思是「有过、但没了」，下一步命令直接让它去读最早还在的那一版。

和 `PURGED`（也是 410，见下一节）的区别：`PURGED` 是管理员手动彻底删除，带删除记录编号；`VERSION_PRUNED` 是规则自动回收，带最早还在的版本。同一份内容两样都碰上时报 `PURGED`。两种都不该重试。

## 四之二、彻底删除（v0.3 开始返回）

「彻底删除」指管理员用 `POST /admin/purge`（命令行 `hum admin purge`）把误提交的密钥、个人信息这类内容从所有路径、所有版本、所有草稿、所有级别里抹掉（方案第 13.9 节）。变更日志和哈希链不动，只留一条删除记录。

| 码 | HTTP | 退出码 | 什么时候出 | 下一步命令（`next`） | details | v0.1 |
|---|---|---|---|---|---|---|
| `PURGED` | 410 | 5 | 读到的内容已被彻底删除（单个读整个请求 410；批量读、比差异只在那一项上标出来）；也用在写入、合入、上传、导入、git 导出想再存或再用这份内容的时候：被抹掉的内容不再收进来 | `hum log <路径>`；`hum audit list --action blob.purge` | `PurgedDetails`：`blob`、`purged_at`、`record`（删除那条操作记录的编号）；请求里指了路径时另带 `path`、`version`。不带删除原因 | 否（v0.3 发） |
| `CONTENT_IN_USE` | 409 | 4 | 彻底删除的内容还在主线最新版里：先在主线上把那些文件改掉或删掉，再删，免得主线读出一个洞 | `hum rm <路径>`，或 `hum write <路径>` 写新内容，再删一次 | `ContentInUseDetails`：`blob`、`paths`（主线最新版里还用着它的路径，最多 1000 个）、`truncated` | 否（v0.3 发） |

- 被抹掉的内容以后又有人提交（写入、合入、上传、git 导入），一律回 410 `PURGED` 拒收。设计没写这一种，这里选「拒绝并说明」，见 DECISIONS D50。
- 预览（`POST /admin/purge:preview`）不改任何东西，不要幂等键。

「会话」指一个 agent 会话：会话钥匙上的 `principal` 加 `agent_session`（第 13.1 节）。同一个会话可能先后用好几把钥匙（第 15.7 节的「每轮钥匙」一轮一把），暂停记在会话上，换钥匙绕不过去。v0.1 只回 `RATE_LIMITED`；v0.2 起同一个会话一小时内撞上自己的额度 10 次（初值），服务端暂停这个会话的写入（见 DECISIONS D47）。

| 码 | HTTP | 退出码 | 什么时候出 | 下一步命令（`next`） | details | v0.1 |
|---|---|---|---|---|---|---|
| `SESSION_PAUSED` | 429 | 7 | 这个会话的写入已被暂停：写接口（要幂等键的那些，包括签钥匙、吊销钥匙、`:resume`）、上传（`PUT .../uploads/{sha256}`）、合入都回它；读照常。只有会话钥匙会被暂停（没有会话号的会话钥匙按钥匙记）；人的钥匙和服务钥匙只限流、不暂停。签发链上的钥匙或管理员跑 `hum key resume` 之前一直这样 | `hum key resume <key_id>`（由钥匙主人或签发人跑） | `{key_id, agent_session, paused_at, reason}`：`key_id` 是触发暂停的那把钥匙；`agent_session` 没有会话号时为空；`reason` v0.2 只有 `rate_limited` | 否（v0.2 发） |

`SESSION_PAUSED` 和 `RATE_LIMITED` 都是 429，区别：`RATE_LIMITED` 等 `Retry-After` 秒后原样重发就行（退出码 6）；`SESSION_PAUSED` 要等人恢复，不该重试（退出码 7），老客户端按「没见过的 429 就退避重试」处理也只是多等几次，不会把写入做两遍。两者都不存进幂等记录：恢复以后用同一个幂等键重发，照常执行一次。

## 四之三、人的 OIDC 登录（v0.5 开始返回）

「OIDC 登录」指人在部署方配的标准 OIDC 发行方那里登录，hum 换给他一把人的钥匙（`source: oidc`，方案第 13.1 节，issue #266）。流程是 `GET /auth/oidc/start` → 发行方 → `GET /auth/oidc/callback` → `POST /auth/oidc/exchange`，网页和 `hum login`（本机回环回调）走同一套；`hum login` 在回调和兑换之间多一步：确认页上点一下（`POST /auth/oidc/confirm`，D56）。这几个接口不带钥匙；管理员解绑 `DELETE /auth/oidc/bindings/{principal}` 要带钥匙。下面的码只有调 `/auth/oidc/…` 的接口才会碰到。

| 码 | HTTP | 退出码 | 什么时候出 | 下一步命令（`next`） | details | v0.1 |
|---|---|---|---|---|---|---|
| `OIDC_NOT_CONFIGURED` | 404 | 5 | 部署没配 OIDC（没设 `HUM_OIDC_ISSUER`），却调了 `start`、`callback` 或 `exchange`（`exchange` 仍先要幂等键，没带键是 400 `IDEM_KEY_REQUIRED`）。`GET /auth/oidc/config` 不回它，回 `enabled: false` | `hum auth set --key-file <文件>`（找管理员发钥匙） | `{}` | 否（v0.5 发） |
| `OIDC_STATE_MISMATCH` | 400 | 3 | 回调没带 `state`（或为空，归这个码，不归 `INVALID_ARGUMENT`：反正指不出是哪一次登录）、带的 `state` 找不到对应的登录、已用过、已过期（`HUM_OIDC_LOGIN_TTL`，默认 10 分钟），或浏览器里登录那一步留的 cookie 对不上（换了浏览器、被跨站诱导回调）。这时 `return_to` 不可信，回调直接回 JSON，不跳转 | `hum login`（网页上重新点登录） | `{}` | 否（v0.5 发） |
| `OIDC_LOGIN_FAILED` | 401 | 3 | 发行方没给通过：回调带了 `error`（比如用户点了拒绝）、拿 code 换令牌失败、ID 令牌校验不过（签名、`iss`、`aud`、`azp`、`exp`、`iat`、`nonce`）。由 `exchange` 回，不在回调里回 | `hum login` | `OidcLoginFailedDetails`：`reason`（`provider_error`、`token_invalid`、`provider_unreachable`）、`provider_error`（发行方的 `error`，比如 `access_denied`；不带 `error_description`） | 否（v0.5 发） |
| `OIDC_EXCHANGE_EXPIRED` | 400 | 3 | 兑换码不认识、已经兑过、过期了（`HUM_OIDC_EXCHANGE_TTL`，默认 60 秒），或 `verifier` 和开始登录时给的 `exchange_challenge` 对不上。四种不区分，免得被人拿来试。确认页的一次性令牌（`POST /auth/oidc/confirm`）不认识、已用过、过期（`HUM_OIDC_LOGIN_TTL`）也回这个码（D56） | `hum login` | `{}` | 否（v0.5 发） |
| `OIDC_SUBJECT_UNMAPPED` | 403 | 3 | 登录本身成功了，但换不成 hum 的钥匙：`HUM_OIDC_NAME_CLAIM` 指的声明没有、值拼不成 `user:<值>`、用 `email` 当名字但 `email_verified` 不是 true、部署方模板要从 `email` 取 `author_email` 但声明没有或 `email_verified` 不是 true；这个主体已经绑定了别的 (issuer, `sub`)，或这个 `sub` 已经绑定了别的主体（`subject_mismatch`，比如发行方那里有人改名成了别人的名字）；这个主体还没绑定，但 hum 里已经有他的人钥匙（`needs_registration`，首次登录不占用已有身份，要管理员先登记，D56）；管理员给他登记过的人钥匙已吊销或过期（`registered_key_unusable`，登记过的人不再退到部署方模板，D56）；配了 `HUM_OIDC_GROUPS_CLAIM`，发行方却把组省略了（`groups_omitted`，组太多时发行方只给 `_claim_names`）或没给、给的不是组编号列表（`missing_claim`、`bad_value`，`claim` 是组声明）；或者这个人既没有管理员登记过同一 `sub` 的人钥匙可当模板，部署方模板（`HUM_OIDC_TEMPLATES_FILE`）也没配到他 | 找管理员：`hum key create --kind person --principal <主体> …`（带 `oidc` 登记），或在部署方模板里加上他 | `OidcSubjectUnmappedDetails`：`reason`（`missing_claim`、`bad_value`、`email_unverified`、`no_template`、`subject_mismatch`、`needs_registration`、`registered_key_unusable`、`groups_omitted`）、`claim`、`principal`（只在 `no_template`、`subject_mismatch`、`needs_registration`、`registered_key_unusable`、`groups_omitted` 时有；`subject_mismatch` 不说对面是谁） | 否（v0.5 发） |

- 为什么兑换码不直接给钥匙：网页的钥匙只放 `sessionStorage`，不进 URL（URL 会留在历史记录里、跨设备同步、被扩展和截图看到），也不用 cookie 当登录态（那样每个写接口都要防跨站请求伪造）。回调只把一个 60 秒、只能用一次、还得配上客户端自己的 `verifier` 的兑换码放在跳转地址里（网页放 `#` 后面，不发给任何服务端；命令行的本机回环放查询参数），客户端再 `POST /auth/oidc/exchange` 从响应体里取钥匙。
- 本机回环要人确认（D56）：`return_to` 是本机回环地址时，回调不直接跳，先出一个服务端渲染的确认页，写明要把登录交给本机哪个端口的程序；点了按钮（带一次性令牌 POST `/auth/oidc/confirm`）才生成兑换码、跳到那个端口。别人做好的登录链接被发行方的登录态悄悄走完，也不会把钥匙交给本机上随便哪个在听那个端口的程序。网页登录（站内路径）照旧直接跳。
- 兑换码什么时候用掉（D56）：签发钥匙和删兑换码在同一个事务里，同一个码并发兑换只有一个拿到钥匙，其余回 `OIDC_EXCHANGE_EXPIRED`；拒绝（`OIDC_EXCHANGE_EXPIRED`、`OIDC_LOGIN_FAILED`、`OIDC_SUBJECT_UNMAPPED`）也用掉码，和它的操作记录同一个事务。签发失败（存储连不上、事务没提交，回 503 `UNAVAILABLE`）时码不作废，在 `HUM_OIDC_EXCHANGE_TTL` 内用同一个幂等键、同样的请求体原样重发就能签出来，这次失败不记操作记录。
- `OIDC_NOT_CONFIGURED` 不用 503 `UNAVAILABLE`：503 的意思是「等一会儿原样重发」，没配的功能重发多少次都不会好。发行方的发现文档或公钥临时取不到时 `start` 回的才是 503 `UNAVAILABLE`；`callback` 连不上 humd 自己的存储（查不到登录、存不了结果）时也回 JSON 503 `UNAVAILABLE`，这时发行方的 `code` 只能用一次，要重新登录，不是刷新页面。
- `exchange` 和别的写接口一样要幂等键；成功过一次又用同一个键、同样的请求体重发，回 409 `SECRET_NOT_REPLAYABLE`（`{key_id}`），和 `POST /keys` 一样（D40）。兑换码那时已经用掉了，重新 `hum login`。
- 主体和 `sub` 绑定：名字声明只说这人叫什么，`sub` 才说他是谁。一个主体最多绑一个 (issuer, `sub`)，一个 `sub` 最多绑一个主体。绑定由管理员发人钥匙时登记 `oidc`（`POST /keys`）建立，或由这个主体第一次成功登录建立（只能走部署方模板，而且只在 hum 里还没有他的人钥匙时；已经有人钥匙的主体首次登录回 `needs_registration`，要管理员先登记，D56）。之后对不上就是 403 `OIDC_SUBJECT_UNMAPPED`（`subject_mismatch`）。人钥匙当模板只认管理员登记过同一 `sub` 的，登录不会替人钥匙补登记：人钥匙往往比部署方模板宽（merge、issue、admin），首次登录就绑的话，谁先在发行方那里占了这个名字谁就继承它。
- 模板顺序（D56）：先本人登记的钥匙，后部署方模板；登记过的人不再退到部署方模板，登记的钥匙吊销或过期后再登录回 `registered_key_unusable`。每人只能有一把登录模板：还有一把没吊销、没过期的登记钥匙时再登记，`POST /keys` 回 409 `ALREADY_EXISTS`（`{kind: oidc_template, id}`），先吊销旧的再登记。
- 解绑和改绑（D56）：管理员 `DELETE /auth/oidc/bindings/{principal}` 删掉绑定，同一事务里把这个主体登记给那个 `sub` 的人钥匙去掉 `oidc`（钥匙照样能用，只是不再当模板），吊销那个绑定登录出来的钥匙和它们签的钥匙，删掉这个 `sub` 还没用掉的兑换码和还没点的确认页（之后兑换、确认都回 `OIDC_EXCHANGE_EXPIRED`），记一条 `auth.oidc_unbind`。改绑就是解绑后再按新 `sub` 登记一把人钥匙；没有单独的改绑接口。要换账号就在解绑后立刻登记新账号：主体如果只有登录出来的钥匙，解绑后任一映射到它的账号（包括旧账号）下一次经部署方模板首次登录成功就会重新绑上。
- 组（D56）：组成员只从登录时的 ID 令牌里取（`HUM_OIDC_GROUPS_CLAIM` 指的声明），只用来选部署方模板，按组编号不按显示名，不建组表、登录完不留。按组匹配模板是后续，现在只检查：配了这个声明，令牌里没有、被省略、不是编号列表都明确拒绝，不当成没有组。
- 登录记录（D56）：未完成的登录和兑换结果存在 PG 表里，不用加密 cookie；`state`、cookie 值、兑换码、确认令牌都只存 sha256，用完即删，过期后清掉，不进备份。未过期的登录最多 `HUM_OIDC_MAX_PENDING_LOGINS` 个（默认 10000），满了 `start` 回 429 `RATE_LIMITED`（带 `Retry-After`），什么也不记。
- `HUM_OIDC_NAME_CLAIM` 指的声明必须由发行方管理员设、用户自己改不了，并且在发行方内唯一、不回收给别人；发行方必须是单租户的（只有本组织的人能登录），不能配多租户或「common」那种入口。绑定只是兜底，不能替代这两条。
- 登录失败、成功都记一条操作记录，动作是 `auth.oidc_login`（`result` 是 `ok` 或 `denied`，`denied` 带上面的码）。`POST /keys` 带 `oidc` 登记成功时另记一条 `auth.oidc_register`（target `principal/<主体>`，detail 带 `issuer`、`sub`、`key_id`，和登记同一个事务）；解绑记 `auth.oidc_unbind`（D56）。

## 五、预留的码（v0.1 不会返回）

先占住名字，免得以后被拿去表示别的意思。

| 码 | HTTP | 退出码 | 以后什么时候出 | 来源 |
|---|---|---|---|---|
| `REVIEW_REQUIRED` | 409 | 7 | 合入规则要求评审，还没评 | 第 14 节（第 7 节写作 `NEEDS_REVIEW`） |
| `CHECKS_REQUIRED` | 409 | 7 | 合入规则要求检查结果，还没有 | 第 7.10、14.8 节 |
| `SECRET_BLOCKED` | 409 | 4 | 写入内容里扫出密钥 | 第 13.8 节 |
| `MOUNT_READ_ONLY` | 423 | 7 | 仓还在影子运行期，只读 | 第 12.3 节 |
| `CHILD_DRAFTS_OPEN` | 409 | 7 | 草稿还有没收回的子草稿 | 第 7.6 节 |
| `USE_FOLD` | 409 | 2 | 子草稿要用 fold 收回，不能直接合入主线 | 第 7.6 节 |

## 六、冲突的结构（`MERGE_CONFLICT` 的 details）

验收第 7 条要求「返回错误码、文件、行号、两边内容、下一步命令」。形状（第 7.5 节）：

```json
{
  "draft_id": "d_01JFR2K9Q8AB3CD4EF5GH6JK7M",
  "rev": 3,
  "base_seq": 1030,
  "against": "main@1042",
  "conflicts": [{
    "path": "/hum/internal/merge/diff3.go",
    "kind": "both_modified",
    "strategy": "text",
    "base": "sha256:…", "target": "sha256:…", "draft": "sha256:…",
    "target_changes": [{ "seq": 1037, "author": "user:bob", "agent_session": "s_91c2", "ticket": "HUM-9" }],
    "hunks": [{
      "base_lines": {"from": 40, "to": 42}, "target_lines": {"from": 40, "to": 43}, "draft_lines": {"from": 40, "to": 41},
      "base": "…", "target": "…", "draft": "…", "truncated": false
    }],
    "resolve": ["draft", "target", "content"]
  }]
}
```

`POST /commit` 的冲突另有 `"draft_state": "conflicted"` 或 `"abandoned"`（D45）；别的接口不带这个字段。

`kind` 的取值：`both_modified`（两边改了同一处）、`modify_delete`（一边改一边删）、`add_add`（两边各自新建了同名文件、内容不同）、`binary`（二进制文件两边都改）、`mode`（权限位两边改得不一样）、`case_collision`、`file_dir`、`regenerate`（预留：生成文件要重新生成）、`stack_parent_gone`（下层草稿被放弃）。

`GET /drafts/{id}/conflicts` 返回的是同一个对象，事件 `draft.conflict` 里也是。

## 七、和第 7 节旧名字的对照

| 第 7.12 节的名字 | 用的名字 | 为什么 |
|---|---|---|
| `PATH_INVALID` | `INVALID_PATH` | 第 9 节的写法，和 `INVALID_ARGUMENT` 对齐 |
| `FILE_DIR_COLLISION` | `FILE_DIR_CONFLICT` | 第 9 节的写法 |
| `STACK_PARENT_OPEN` | `STACK_NOT_READY` | 第 9 节的写法；还覆盖「下层有更新没跟上」 |
| `REF_FROZEN` | `FROZEN` | 第 9 节的写法 |
| `IDEMPOTENCY_KEY_REUSED` | `IDEM_KEY_REUSED` | 第 9 节的写法 |
| `BLOB_NOT_UPLOADED` | `BLOB_MISSING` | 第 9 节的写法 |
| `NEEDS_REVIEW` | `REVIEW_REQUIRED`（预留） | 第 9、14 节的写法 |
| `CONFLICT_UNRESOLVED` | 保留 | 第 9 节没有，但写入流程要用 |
| `IDEM_IN_PROGRESS`（409 + Retry-After） | 保留第 7 节的做法 | 第 9 节写的是「等 30 秒再回 503」，占着连接没好处 |

HTTP 状态按第 9 节：`OUT_OF_DRAFT_SCOPE`、`NOT_TEXT`、`HASH_MISMATCH` 都是 422。
