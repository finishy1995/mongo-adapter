# mongo-adapter

[English](README.md) · 简体中文

mongo-adapter 把应用的读写请求转给 MongoDB 数据库。它可以帮老应用连上新版数据库，也能让应用在数据库搬到新服务器后继续使用原来的连接地址。

## 适用场景

遇到以下任一问题，都可以参考对应场景的解决方案。

### 非官方驱动与老驱动

- **能连上，却查不了数据。** [Skynet](https://github.com/cloudwu/skynet) 用 [C 和 Lua 自行实现了 MongoDB 驱动](https://github.com/cloudwu/skynet/discussions/1619)。老版 Skynet、已停止维护的 [mgo](https://github.com/go-mgo/mgo) 和部分旧版官方驱动都可能使用[新版 MongoDB 不再支持的查询协议](https://www.mongodb.com/docs/manual/legacy-opcodes/)。
- **连不上云数据库。** MongoDB 官方托管的云数据库 [Atlas](https://www.mongodb.com/docs/atlas/driver-connection/) 要求用 TLS 加密传输。老版 Skynet 的 MongoDB 驱动没有内置 TLS，mgo 则需要[自行接入 TLS](https://pkg.go.dev/gopkg.in/mgo.v2#DialInfo)。
- **支持 TLS，也可能跟不上新版本。** 为了用上 [TLS 1.3 等新版本](https://www.mongodb.com/docs/atlas/reference/faq/security/)的安全特性，多个老应用可能都要升级驱动、运行环境或加密库。
- **主节点切换后恢复慢。** 旧版官方驱动可能较晚[发现新主节点](https://www.mongodb.com/community/forums/t/mongodb-node-js-driver-3-6-0-released/7366)，对[读写失败后自动重试](https://pymongo.readthedocs.io/en/3.12.3/changelog.html#changes-in-version-3-9-0)的支持也因版本而异。
- **维护后请求排队、超时。** 可用连接耗尽时，重建连接太慢会延长业务中断时间。部分[老驱动](https://pymongo.readthedocs.io/en/4.0/changelog.html)无法用 [`maxConnecting`](https://www.mongodb.com/docs/manual/administration/connection-pool-overview/) 调整同时新建的连接数。
- **连接池参数不通用。** 例如，[官方 C++ 驱动当前的文档](https://www.mongodb.com/docs/languages/cpp/cpp-driver/current/connect/connection-pools/)未列出设置连接最长空闲时间的 `maxIdleTimeMS`。

**保留原有驱动，让 adapter 转换请求**

应用可以用标准的 MongoDB 连接串（URI）直接连接 mongo-adapter。在[兼容范围内](#兼容范围)，通常只需修改地址和端口，**不用改代码，也不用升级驱动**。mongo-adapter 可以转换这些旧式请求，并独立配置数据库侧的 TLS 和连接池。

![同机部署示例。老应用把查询发给 adapter，由它转换请求，再通过 TLS 连接新版 MongoDB。](architecture/use-cases/driver-compatibility.svg)

图中应用和 adapter 部署在同一台机器上。adapter 也可以部署在独立服务器上，此时还需[保护应用到 adapter 之间的连接](#老驱动与-tls)。

### 版本升级与数据库迁移

- **风险太大，不敢动生产库。** 多个业务系统共用一个数据库，升级或迁移牵一发而动全身。万一出了问题，能不能及时退回去，又不丢掉刚写入的数据？
- **不知道哪些代码要改。** 版本说明列出了变化，却很难看出哪些应用、哪些查询会受影响。
- **查询成功，结果却变了。** 例如从 [MongoDB 8.0](https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/) 开始，查询 `null` 不再匹配旧数据中的 `undefined` 值，同一张报表可能少算几笔。
- **迁移要求零停机。** 复制数据期间，旧库还在接收新订单。切换时既要确保新库收到了最后一笔订单，又要避免所有应用同时改地址、重启。

**不用 adapter，通常怎么迁移？**

1. **停写后导出、恢复。** 暂停业务写入，用 [`mongodump` 和 `mongorestore`](https://www.mongodb.com/docs/atlas/architecture/current/migration/) 把数据从旧库搬到新库，核对后再恢复写入。整个过程都要停写，数据量很大、停机窗口又短时，几乎不可行。
2. **只用同步工具。** 能接受短暂停写时，通常优先考虑这种方式。用 [MongoShake](https://github.com/alibaba/MongoShake) 等工具在旧库正常服务时复制存量数据、持续同步增量。最后[暂停写入，确认追平](https://www.mongodb.com/docs/mongosync/current/reference/cutover-process/)，再把应用切到新库，停机时间更可控。
3. **应用双写，配合同步工具。** 改造业务代码，让应用把新数据同时写到两边，用工具补齐历史数据。处理得当可以[不停服迁移](https://stripe.com/blog/online-migrations)，难点是保证两边数据一致。例如，同一笔订单只在一个库写成功时，要能补写，又要避免重试生成重复订单。

![三种迁移方式的停写时间对比。离线导出和恢复期间一直停写，单独使用同步工具只在最后切换时停写，应用双写配合同步工具可以全程保持写入。](architecture/use-cases/migration-options.svg)

**只要涉及 MongoDB 版本升级，无论是否使用 adapter，都要校验版本差异。** 先确认驱动和迁移工具支持新旧版本，再用相同的业务数据和请求核对两边的查询结果、写入行为和错误处理。

- **不用 adapter**，通常要对照 MongoDB 的版本说明，查请求日志和应用代码，找出哪些业务可能受影响。如果想先让新库承接少量真实查询，再切换写入，就要在应用或现有的路由层安排分流和切换。
- **接入 adapter 后**，可以通过 [`GET /compatibility`](#安全扫描) 查看哪些库、集合和命令可能受版本变化影响，再回到应用代码里核对。等新库追平后，先让它承接一小部分真实查询，验证通过后再[在线切换写库](#在线切换写库)。试读和切换期间，应用始终使用同一个连接地址。

**用 adapter 分步迁移，提前演练每一步的回退方案**

mongo-adapter 可以同时连接多个 MongoDB 集群，每个集群都是一个目标（target）。**同一时间只有一个目标接收业务写入，其他目标都可以按比例分担读请求。** 迁移时，可以先用 [MongoShake](https://github.com/alibaba/MongoShake) 等外部工具把数据从旧库同步到新库。旧库继续处理全部读写，应用可以分批接入 adapter。

初次同步中断，旧库仍能继续服务。分批接入遇到问题，受影响的应用可以恢复直连旧库。试读出现异常，可以把新查询全部切回旧库。**一旦新库接收了写入，回切前就要先通过反向同步让旧库追平，并核对数据。**

从首次同步到切换和回退，每个环节都要检查同步进度和关键业务数据，尽可能保障数据的最终一致性和业务的持续可用性。

![应用始终连接同一个地址。外部工具同步数据，adapter 在切换前写旧库，切换后写新库。](architecture/use-cases/migration.svg)

![02B 单实例切换时间线。以 100 毫秒窗口为例，旧写在第 60 毫秒完成，第 30 毫秒到达的普通写等待约 70 毫秒后发往新库。](architecture/use-cases/cutover.svg)

图 02B 中，单个 adapter 的[切换窗口](#切换窗口内的请求)默认为 100 毫秒，可通过 `switch-delay` 调整。新库是否已追平，需要通过同步工具另行确认。

<details>
<summary>展开查看迁移六步图解（第六步可选）</summary>

**第一步　同步旧库和新库**

![旧库继续读写，外部工具把存量数据和后续变更同步到新库，也可以同步到独立的分析库。](architecture/use-cases/migration-1-sync.svg)

先用 [MongoShake](https://github.com/alibaba/MongoShake) 等支持变更数据捕获（CDC）的工具把旧库已有的数据复制到新库，再持续同步新增、修改和删除的数据。如果有多个目标，分别核对数据、索引和同步进度。此时所有业务读写都留在旧库。

**图中的分析库是可选的。** 如果同步工具不需要分析库，或已内置分析库，就无需单独部署。分析库的配置和维护不在 mongo-adapter 的职责范围内。

**第二步　让应用分批接入 adapter**

![应用 A 已通过 adapter 访问旧库，应用 B 暂时直连旧库。](architecture/use-cases/migration-2-connect.svg)

不必等新库追平，也不必让所有应用同时改地址。沿用[配置示例](#目标配置)中的名称，把 `write-target` 设为旧库 `legacy`，其他目标的 `read-percent` 都设为 `0`。逐个修改应用的连接串，哪一批出现问题，就让那一批恢复直连旧库。

如果担心 `parse` 转换请求会影响业务，可以对兼容的旧库先用 `forward`，原样转发业务报文。对照直连时的错误率、延迟和业务结果。若写入超时，先核实是否已写入，再决定是否重试。

**第三步　排查版本差异，试读新库**

![两库示例。旧库接收全部写入和 95% 可分流查询，新库接收 5% 可分流查询。](architecture/use-cases/migration-3-reads.svg)

`GET /compatibility` 提示的是 MongoDB 跨版本的行为变化。即使直连新库，同一条查询也可能返回不同结果。按提示找到业务代码，在新旧库上核对预期结果，必要时修改应用的查询或处理逻辑。

确认同步追平后，可以把新库 `upgraded` 的 `read-percent` 设为 `5`，调用 [`POST /reload`](#配置重载) 让它承接 5% 符合条件的真实查询。**5% 只是建议的起始比例。** 可以根据业务需求、响应时间和错误率，随时多次调高或调低读比例，每次修改后调用 `POST /reload` 使配置生效。

只读查询本身不会修改数据，但可能读到滞后的结果。发现异常就把比例改回 `0` 并再次重载，让旧库重新承接 100% 的新查询。已有游标仍在原库取数。

**第四步　保持增量同步，切换写库**

![应用始终连接 mongo-adapter。切换时 adapter 暂存新写入，等旧写完成并复查新库主节点。检查通过后切到新库，失败则保留旧库。外部 CDC 持续同步。](architecture/use-cases/migration-4-switch.svg)

**应用连接地址不变，由 mongo-adapter 切换写入目标。** 在普通切换窗口内，adapter 让新到的写请求短暂等待，等已发往旧库的写入完成，再复查新库的主节点。检查通过后，窗口一结束就把后续写入发往新库。检查失败则继续使用旧库。

每个 adapter 只能暂存经过自己的请求。确认全量复制完成、增量同步能持续追平、兼容性问题已解决后，按[切换检查清单](#在线切换写库)在所有入口统一暂存新写入，阻止绕过 adapter 的写入。用同步工具确认旧库最后一笔写入已到达新库。

**切换期间保持旧库到新库的 CDC 运行。** 将 `write-target` 改为新库，把所有目标的 `read-percent` 设为 `0`，再调用 `POST /reload`。这样，新的读写请求就会一起切到新库。逐个检查 `GET /status`，确认所有实例都指向新写库后，再调整同步工具的同步方向。

**第五步　反向同步，验收并准备回切**

![应用通过 adapter 读写新库，CDC 从新库同步到旧库，回切前须验证旧库已追平。](architecture/use-cases/migration-5-rollback.svg)

核对数据后，协调停止旧库到新库的同步，记录新库开始接收业务写入前的位点。从该位点启动新库到旧库的 CDC，确认能覆盖每一笔新写入后再放行业务。验收时检查订单等关键数据、错误率和响应时间。

如需回切，先暂存新写入，等新库在途写入完成，确认旧库已追平并核对数据。再把 `write-target` 改回 `legacy`，调用 `POST /reload`。逐实例确认切换成功、停止反向同步后再放行。

**第六步（可选）　分批直连新库，停用 adapter**

![应用 A 已直连新库，应用 B 仍通过 adapter 访问同一个新库。所有应用都改为直连、旧连接全部关闭后，即可停用 adapter。](architecture/use-cases/migration-6-direct.svg)

第五步验收通过后，可以继续使用 adapter，也可以随时像第二步那样分批修改应用的 MongoDB 连接串（URI），把地址从 adapter 换成新库的实际地址。

先确认应用的驱动、TLS 和账号权限支持直连新库。每改完一批，就验证读写是否正常。遇到问题，可以只把这一批的 URI 改回 adapter。**所有应用都已直连、原有连接已关闭、在途请求已处理完毕后，就可以完全关闭 adapter。**

已经直连的应用不会随 `POST /reload` 切换写库。如需回切旧库，记得把这些应用也纳入第五步的回切流程。

</details>

**任一阶段遇到 adapter 故障，都可以绕过它吗？** 可以。每一步都可以把应用的 MongoDB 连接串（URI）直接指向当前正式库。从第一步到第四步切换生效前，**直连旧库**。第四步切换生效后，包括第五步和第六步，**直连新库**。

### 读扩容与灾备演练

- **跨云或异地分析。** 一般可以增加只读节点来[分担查询](https://www.mongodb.com/docs/manual/core/read-preference/)。如果主库在 AWS，分析团队在阿里云或其他地区跑报表，可能还需要就近查询一份独立的数据副本。
- **备份能恢复吗？** 能恢复到什么时间点？恢复后，应用还能正常读写吗？
- **读到的内容和主库一致吗？** 例如，同一笔订单在两边的金额和状态是否相同？

**让 adapter 把部分查询分给读库或灾备库**

外部工具同步数据后，可以让 mongo-adapter [按比例分配查询](#读分流)。先让读库或灾备库承接少量真实查询，观察响应时间和错误率，再决定是否提高比例。写入和事务仍由写库处理。

**通过连接串指定读库（待实现）**　目前，连接同一个 adapter 实例的应用共用一套读分流比例。计划让各应用在 MongoDB 连接串（URI）中直接指定读库。例如，报表应用可以指定分析库，部署在阿里云的应用可以指定阿里云上的读库。

![当前按比例分配读请求。待实现的连接串选库功能可让报表查询走分析库、阿里云应用的查询走阿里云读库。跨库校验读也待实现。](architecture/use-cases/read-routing.svg)

每次查询只发往一个库。灾备演练时，还要在隔离环境里恢复备份，确认恢复时间点，用业务账号试读、试写，并另行比对同一时间点两边的数据。

## 常见问题

**为什么要用 adapter？** 多个应用各自升级驱动，往往要分别改代码、联调和发布。把协议转换、数据库侧 TLS 和路由放在 adapter 里，各应用就能复用这些能力。在适用的场景里，这能降低改造复杂度、节省开发人天。评估收益时，也要计入多一跳的延迟、代理运维和回归测试成本。

**引入额外的中间件会有性能损耗吗？** 会。如果数据库处理一次请求需要几十毫秒，adapter 增加的耗时通常只占很小一部分。查询本身很快或 adapter 跨机部署时，建议参考[性能测试](#性能测试)，对比直连和经过 adapter 的耗时。

**应用的连接串怎么改？** 例如，把 `mongodb://db.example.com:27017/shop` 改成 `mongodb://adapter.example.com:37017/shop`，数据库名仍是 `shop`。如果原地址已经指向 adapter，登录方式和连接参数也兼容，连应用配置都可以保持不变。

**[解析和转发模式](#兼容范围)怎么选？** 常规部署选 `parse`。如果担心命令转换影响原有业务，可以先在兼容的旧库前使用 `forward`，通过专用 TCP 连接转发原始业务报文，单独观察接入代理的影响。跨机转发需要额外的加密隧道。两种模式都可以[在线切换到解析目标](#在线切换写库)。

**能保证迁移时零停机吗？** 可以提供有限度的保证。adapter 可以在线切换写库，应用无需更改连接地址。切换时，新的写入可能[短暂等待](#切换窗口内的请求)，[已有事务可能中断](#切换写库时的事务)。要保持应用在线，还需协调所有写入方，确认旧库停止接收写入、新库追平，并提前演练超时和故障恢复。

**灾备库能正常查询，就能接管业务吗？** 还要验证数据是否追平、写入权限是否正确、切换后能否处理真实负载。adapter 不会自动把灾备库提升为写库。

**用了 adapter 还需要测试吗？** 需要。任何项目、工具和代码都可能有缺陷。已验证的功能、环境和限制见[测试](#测试)。上线前应尽可能在隔离环境中复现真实命令、权限、TLS、峰值负载和超时设置，演练切换与故障恢复。

## 兼容范围

老驱动需要转换请求，或数据库要求 TLS，选 **`parse`**。驱动本来就能直连旧库，想保留原有的读写方式，选 **`forward`**。每个目标可以独立配置，例如旧库用 `forward`，新库用 `parse`。

| 功能 | 解析模式 `parse` | 转发模式 `forward` |
| --- | --- | --- |
| 读写请求 | [转换旧请求](#解析模式的限制与处理办法)，按原协议返回结果。 | [原样转发](#转发模式的限制与处理办法)，目标库须能识别原命令。 |
| 连接管理 | 每个目标可独立配置 Go 驱动连接池。 | 每条应用连接使用专用的 TCP 连接。 |
| 数据库侧 TLS | 可按目标启用。 | 无内置 TLS，跨机需加密隧道。 |
| [应用登录](#应用登录) | adapter 可验证 SCRAM，使用应用账号或指定账号连接目标库。 | 由 MongoDB 认证。开启应用登录后还会核对登记账号。 |
| [目标配置](#目标配置) | 可配置多个目标，支持标准 URI 和 SRV 地址。 | 最多一个目标，支持单个主机或指定名称的副本集。 |

**两种模式共用的功能**

- **[读分流](#读分流)和[在线切换写库](#在线切换写库)**　只有一个目标接收业务写入。符合条件的查询可以按比例分配，后续批次仍从原库读取。数据同步由外部工具负责。
- **可重试写和[事务](#事务支持)**　上游副本集支持时，保留应用的会话标识和事务编号。事务始终走写库。切换前需[关闭自动写重试](#安全扫描)，并结束已有事务。
- **[兼容性提示](#安全扫描)和[监控](#http-监控)**　两种模式都可以用 `GET /compatibility` 查找已知的版本差异，用 `GET /status` 查看各目标状态，再通过 [`POST /reload`](#配置重载) 调整配置。

已验证的驱动、数据库版本和场景见[测试](#测试)。

### 两种模式都不支持什么

- **应用直连 adapter 时使用 TLS。** 应用入口没有内置 TLS。同机部署可让 adapter 只监听 `127.0.0.1`。跨机部署时，用加密隧道保护这段连接。若应用要求 TLS，可在 adapter 前部署 TLS 终止代理。详见[老驱动与 TLS](#老驱动与-tls)。
- **应用发送压缩报文。** 在客户端关闭网络压缩。例如，使用 [PyMongo](https://www.mongodb.com/docs/languages/python/pymongo-driver/current/connect/connection-options/network-compression/) 时，去掉连接串里的 `compressors=zlib` 等设置，也不要向 `MongoClient` 传入 `compressors`。修改后重新建立连接。
- **带校验和的 `OP_MSG`。** 若客户端提供报文校验和开关，可在连接 adapter 时关闭。自研客户端应同时清除 [`checksumPresent` 标志](https://www.mongodb.com/docs/manual/reference/mongodb-wire-protocol/)并省略末尾的校验和。若客户端必须发送校验和，请直连数据库。
- **分片集群事务。** 需要这类事务时，让应用绕过 adapter，通过分片集群的 [`mongos`](https://www.mongodb.com/docs/manual/core/sharded-cluster-query-router/) 执行整个事务。副本集事务见[事务支持](#事务支持)。

**直连的应用不会随 adapter 切换写库。** 迁移时，请把这些应用也纳入[写库切换流程](#在线切换写库)。

### 解析模式的限制与处理办法

- **不能转换所有旧式请求。** `parse` 能转换常见的 `OP_QUERY` 查询（包括旧版 PyMongo 的 raw 和 exhaust 查询）、`OP_GET_MORE` 翻页和无回执的 `OP_INSERT`、`OP_UPDATE`、`OP_DELETE`。遇到不支持的旧查询选项，可改用 `find` 等标准命令，或升级驱动。
- **不支持旧式密码认证。** 收到 `getnonce` 响应不代表登录成功。请使用支持 SCRAM 的驱动，并按[应用登录](#应用登录)配置账号。
- **不能用 `getLastError` 追查多笔写入。** 它只支持同一连接上紧邻的上一笔旧式写入和默认确认方式。需要逐笔确认或指定 `writeConcern` 时，改用有回执的写入命令。
- **不能原样发送超大批次。** 解析模式在握手时公布的上限为每条消息 16 MiB + 16 KiB、每批 1,000 次操作。上游限制更小时以其为准。让驱动按握手结果拆批，自研客户端还要为命令字段和数组键预留空间。

自研客户端可将命令发往 `<db>.$cmd`（`OP_QUERY`），或使用只含一个正文的 `OP_MSG`。文档序列仅支持 `insert`、`update`、`delete` 和 `bulkWrite`。

### 转发模式的限制与处理办法

- **不能把旧请求改成新命令。** adapter 仍会处理握手、检查命令和事务字段。通过检查的业务报文会原样转发，例如旧式集合查询 `OP_QUERY`。如果目标库已不支持该查询，请将目标改为 `mode: parse`。
- **不支持数据库侧 TLS、SRV 地址或共享连接池。** 需要这些能力时改用 `parse`。数据库要求 TLS 时，在解析目标的 URI 中启用 `tls=true`。同一份配置最多有一个 `forward` 目标，其他目标使用 `parse`。
- **不能把登录状态转到另一条连接。** 转发目标的 URI 和配置字段不能带账号密码。应用在专用连接上向 MongoDB 认证。切换到需要认证的转发写库时，尚未在该库登录的客户端需重连。若断开时有写入未收到回执，请先核对写入结果再决定是否重试。

## 运行

使用 Go 1.25 或更新版本。将[目标配置](#目标配置)中的示例保存为 `adapter.yaml`，替换数据库地址，并按[配置重载](#配置重载)的说明准备管理令牌。应用端口和管理端口都应限制访问。管理端口始终提供需要认证的配置重载接口。应用侧 SCRAM 登录可按需开启。

```sh
go build -o mongo-adapter .
./mongo-adapter -config=adapter.yaml
```

只有一个解析目标时，也可以运行 `./mongo-adapter -uri='mongodb://127.0.0.1:27017' -listen=127.0.0.1:37017 -expose=127.0.0.1:37017`。单目标和多目标使用相同的事务与配置重载逻辑。

[常规部署图](architecture/normal.drawio.png) · [跨区域部署图](architecture/cross-region.drawio.png)

### 老驱动与 TLS

在 `parse` 模式下，adapter 在握手时向客户端公布自己的地址。以一次普通的集合查询为例，adapter 将受支持的[旧式查询](protocol/legacy.go)转换成 `find` 命令，交给独立的 [Go 驱动连接池](network/credentials.go)执行，再按原客户端协议编码回包，用 `responseTo` 对应原请求 ID。接入前请确认[解析模式的限制](#解析模式的限制与处理办法)和驱动能接受的协议版本。

下例假设应用支持 SCRAM，数据库证书由受信任的 CA 签发。启动前创建[管理令牌文件](#配置重载)，启动后[登记应用账号](#应用登录)，并在目标库授予所需权限。

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
http-listen: '127.0.0.1:8080'
admin-token-file: /etc/mongo-adapter/admin.token
auth-enabled: true
write-target: orders
targets:
  - name: orders
    mode: parse
    uri: 'mongodb://db-a.example.com,db-b.example.com/?replicaSet=orders&tls=true'
```

- **应用侧**　adapter 的应用入口没有内置 TLS。同机部署可像上例一样使用回环地址，限制能访问明文端口的进程。独立部署时，将 `listen` 设为代理所在机器的监听地址，`expose` 设为应用可访问的地址，并通过加密隧道等方式保护跨机连接。
- **数据库侧**　由 adapter 独立启用 [Go 驱动的 TLS](https://www.mongodb.com/docs/drivers/go/v1.x/fundamentals/connections/tls/)，避免为兼容旧客户端而降低数据库的 TLS 安全要求。私有 CA 可通过 `tlsCAFile` 指定。保留[证书与主机名校验](https://www.mongodb.com/docs/manual/reference/connection-string-options/#tls-options)，并测试错误主机名或不受信任的证书会被拒绝。
- **后量子密码迁移**　数据库侧的 TLS 能力可单独升级。例如，[Go 已支持](https://go.dev/doc/go1.24#crypto/tls)混合密钥交换 `X25519MLKEM768`，其中 ML-KEM 已由 [NIST 标准化](https://csrc.nist.gov/pubs/fips/203/final)。实际协商结果取决于构建版本、运行配置和对端能力。请逐段核实 TLS 握手选用的密钥交换组，验证范围见[测试](#测试)。

## 目标配置

下面的迁移示例包含兼容旧驱动的源库和两个独立的解析目标。假设本机应用可信且未启用客户端认证，通往转发源库的链路已单独保护。每个解析目标可以使用独立的服务账号。源库也要直接使用数据库 TLS 时，将其配置为 `mode: parse`，并在示例副本集 URI 末尾加上 `&tls=true`。

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
http-listen: '127.0.0.1:8080'
admin-token-file: /etc/mongo-adapter/admin.token
write-target: legacy
switch-delay: 100ms
read-timeout: 10s
targets:
  - name: legacy
    mode: forward
    uri: 'mongodb://old-a:27017,old-b:27017/?replicaSet=old'
    priority: 100
  - name: upgraded
    mode: parse
    uri: 'mongodb://new-a:27017,new-b:27017/?replicaSet=new&tls=true'
    priority: 50
    read-percent: 0
  - name: reporting
    mode: parse
    uri: 'mongodb://reports:27017/?directConnection=true&tls=true'
    priority: 10
    read-percent: 0
```

切换前，客户端连接串可用 `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`。平时连接支持可重试写的副本集时，可保留自动重试，关闭时机见[安全扫描](#安全扫描)。使用有回执的写入，超时时间应覆盖切换窗口和命令执行时间。配置文件只接受一份 YAML 映射。启动时明确指定的命令行参数在每次重载时也优先于文件设置。

| 参数 | 行为 |
| --- | --- |
| `targets` | 1–256 个独立部署。建议使用稳定且唯一的名称。省略时按文件顺序命名为 `target-1`、`target-2` 等。 |
| `mode` | `parse` 使用目标的 Go 驱动连接池转换并执行命令。最多允许一个 `forward` 目标，为每条客户端连接建立专用的上游 TCP 连接。 |
| `uri` | 解析目标使用 MongoDB URI。转发目标只接受单个主机，或带副本集名称的种子列表。转发 URI 不能带凭据或 TLS 参数。 |
| `username`、`password` | `parse` 目标的可选字段。每个字段单独取值，依次优先使用目标配置、URI、已登录的应用账号。见[目标凭据](#目标凭据)。 |
| `priority` | 整数越大越优先，相同时按文件顺序。 |
| `write-target` | 写目标的准确名称。省略时选优先级最高的目标。重载导致写目标变化时同样会暂停写入。 |
| `read-percent` | 0–100 的整数，默认 0。按优先级分配，余量由写库承接。 |
| `switch-delay` | 一次暂停写入的窗口，**包含**等待在途写入完成的时间。默认 `100ms`，接受 `0s` 到 `1h` 的 Go 时长。设为零时，普通切换要求写库已无在途写入。 |
| `read-timeout` | 经驱动路由的读操作超时，默认 `10s`。 |
| `listen`、`expose` | 应用监听地址（默认 `0.0.0.0:27017`）和握手时公布的地址。远程客户端需要能访问 `expose`。 |
| `http-listen` | 管理与状态接口共用的地址。默认使用回环随机端口 `127.0.0.1:0`，实际端口记录在 INFO 日志中。 |
| `admin-token-file` | 配置重载和账号管理共用的 Bearer 令牌文件。首次使用时自动生成受保护的默认文件 `.mongo-adapter/admin.token`。自定义路径需要提前创建文件。 |
| `auth-enabled` | 是否要求每条应用连接登录，默认 `false`。管理端的修改操作始终需要认证。 |
| `auth-file` | 本地账号文件，默认 `.mongo-adapter/users.json`。同目录的 `.key` 文件也需持久化。 |
| `plugins`、`loglevel` | 可选的 `status,tps` 日志插件和日志级别（默认 `INFO`）。 |
| `relay-idle-wake` | 本地事件循环空闲时的唤醒间隔，默认关闭。开启会额外消耗 CPU。 |

确保各端点在 SRV 解析、别名展开和副本集发现后仍彼此独立。双目标部署也可使用旧参数 `-uri=... -mirror-uri=... -read-split=70:30`，对应转发写库和解析读库。这组参数不能与 `targets` 同时使用。

### 读分流

核对基线数据并确认增量同步（CDC）追平后，可为 `upgraded` 设置 `read-percent: 30`，为 `reporting` 设置 `read-percent: 10`，写库承接余下的 60%。如果两个目标按优先级先后申请 70% 和 40%，实际份额为 70% 和 30%。未来准备接管写入的目标也可以暂时不分配读流量。

所有客户端共用加权调度。符合条件的 `find`、`count`、`distinct` 和部分只读 `aggregate` 在初次查询时选一个目标。保留命名空间、因果读、不符合分流条件的命令、DDL 以及含 `$out` 或 `$merge` 的管道留在写库。读库后台探测失败后，原本分给它的新读请求回到写库，已发送的命令不会改发到其他目标。探测正常的读库仍可能有复制延迟。要求写后立即可见时，其他目标的读份额应保持为零。

**灾备演练**　先让灾备库承接少量读请求，观察 [`/status`](#http-监控) 中各目标的 `reads`、`fallbacks` 和 `ok`，同时检查延迟、错误和外部复制进度。写入接管与恢复需要另行演练，仅靠读流量无法确认灾备库能否接管写入。

**跨库校验读（待实现）**　目标是在不同库上执行同一条查询并比较结果。现阶段可在相同复制位点或静止的数据副本上，用独立工具按稳定顺序核对主键、字段和 BSON 类型。仓库里的比对工具仅适用于 [Docker Compose 冒烟测试](#docker-compose-冒烟测试)中的负载。

分流查询的后续批次仍由原目标负责，即使换了客户端连接或切换了写库也是如此。解析模式下，分流游标使用合成 ID，绑定连接池、命名空间、账号和会话。每个池最多保留 256 个游标，空闲 5 分钟后过期。一次 `killCursors` 可以清理多个目标的游标。在旧游标结束前保持原部署可用。

原始响应和分流策略以外的命令保留原生游标 ID。adapter 记录最近 4,096 个原生 ID 及其归属。不同部署产生相同 ID 时，以最近的响应为准。未知的原生 ID 会发往当前写库。如果可能碰到这些限制，请在切换前结束长时间扫描。

### 应用登录

`auth-enabled: false` 时，如果只有一个转发目标，客户端可以直接向 MongoDB 认证。解析模式或多目标配置若要使用客户端凭据，需开启 `auth-enabled: true`。禁止不受信任的客户端访问匿名入口。

在顶层配置中加入下列设置即可启用应用登录。账号管理和配置重载使用[同一个令牌](#配置重载)。

```yaml
auth-enabled: true
auth-file: /var/lib/mongo-adapter/users.json
admin-token-file: /etc/mongo-adapter/admin.token
http-listen: '127.0.0.1:8080'
```

挂载账号文件所在的**目录**，并允许 adapter 写入。如果文件不存在，账号表初始为空，登记前应用无法访问。每条记录保存用户名、认证库、加盐的 SCRAM 验证信息和[用 AES-GCM 加密的凭据](https://pkg.go.dev/crypto/cipher#NewGCMWithRandomNonce)。adapter 在 `<auth-file>.key` 创建一个随机的 32 字节密钥，两个文件的权限均为 `0600`。**同时拿到这两个文件的人可以还原密码。** 保护目录和备份，重启时保留密钥。已有账号数据的情况下，密钥缺失或错误都会导致加载失败。

使用 `PUT /auth/users` 创建账号或轮换密码，也接受 `POST`。JSON 字段包括 `username`、`password` 和可选的 `authSource`（默认 `admin`）。下例交互读取密码，避免密码出现在命令行、YAML 或 shell 历史中。内置 HTTP 监听器没有 TLS，请使用回环地址或可信的 TLS 终止层。

```sh
python3 - <<'PY'
import getpass, json, pathlib, urllib.request
token = pathlib.Path("/etc/mongo-adapter/admin.token").read_text().strip()
body = {"username": "orders", "authSource": "admin", "password": getpass.getpass()}
req = urllib.request.Request("http://127.0.0.1:8080/auth/users", method="PUT",
    headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
    data=json.dumps(body).encode())
print(urllib.request.urlopen(req, timeout=10).status)
PY
```

删除账号时，向 `DELETE /auth/users` 仅提交 `username` 和 `authSource`。操作成功返回 HTTP 200。轮换密码和删除账号都会使旧登录失效，并回收继承该账号凭据的连接池。账号更新与配置重载互斥。该接口只管理本地账号表，不会创建或修改 MongoDB 用户。

应用沿用原有 MongoDB URI 凭据，例如 `mongodb://orders:<percent-encoded-password>@127.0.0.1:37017/shop?authSource=admin&directConnection=true&retryWrites=false`。如果认证库与 URI 中的业务库不同，请显式设置 [`authSource`](https://www.mongodb.com/docs/manual/reference/connection-string-options/#authentication-options)。登录前允许拓扑发现。未认证的命令返回错误码 13，登录失败返回 18，禁止执行的无回执写会导致连接关闭。

### 目标凭据

[SCRAM 客户端](https://specifications.readthedocs.io/en/latest/auth/auth/)发送用户名及挑战应答。只有管理员在登记时向 adapter 提供密码。adapter 使用该凭据分别登录需要它的解析目标。启用路由前，请在各 MongoDB 部署上建好相应账号并授权。

```yaml
auth-enabled: true
targets:
  - name: orders
    mode: parse
    uri: 'mongodb://orders-a,orders-b/?replicaSet=orders&tls=true'
    # 每个应用账号使用独立的认证连接池。
  - name: reports
    mode: parse
    uri: 'mongodb://reports/?authSource=admin&tls=true'
    username: report_reader
    password: 'REPLACE_IN_PRIVATE_CONFIG'
    read-percent: 20
```

| 目标配置 | 后端使用的身份 |
| --- | --- |
| 解析模式，未配置凭据 | 启用应用登录时使用已登记的用户名、密码和认证库。未启用时使用匿名连接。 |
| 解析模式，显式配置凭据 | 用户名和密码分别取值，依次优先使用目标字段、URI 中的用户信息、已登记账号。两项都由目标提供时，所有获准访问的客户端共享该身份的权限。未启用应用登录时，两项须同时提供或同时省略。 |
| 解析模式，指定 `authSource` | 即使用户名或密码来自已登记账号，URI 中的 `authSource` 仍然优先。配置完整凭据且未指定该选项时，使用 URI 中的数据库或 `admin`。 |
| 转发模式 | URI 和目标字段都不能带凭据。客户端在专用连接上做原生认证。启用应用登录时，如果当前写库处于转发模式，登记时会向该库验证凭据。 |

读、写、可重试命令和事务使用相同的取值顺序。驱动在各目标上独立协商 SCRAM。继承的账号登录失败时，不会退回匿名控制连接池。adapter 不复制 MongoDB 角色，请分别核对各库权限。详见[认证设计](architecture/authenticated-cutover.md)和[功能测试](#功能测试)。

### 事务支持

如果上游副本集支持显式多文档事务，`parse` 和 `forward` 模式都可以使用，包括单目标、开启或关闭应用登录的情况。adapter 保留客户端会话 UUID、事务编号、`autocommit`、`startTransaction`、提交和中止命令。即使读库占全部读份额，事务内的所有语句仍发往写库。同一会话使用同一个 adapter，设置 `directConnection=true`，不要固定副本集名称，并关闭压缩。写库具备副本集能力时，adapter 会在握手中公布该能力。

MongoDB 将[事务绑定到会话](https://www.mongodb.com/docs/manual/core/transactions/#transactions-and-sessions)。副本集事务要求[功能兼容版本至少为 4.0](https://www.mongodb.com/docs/manual/core/transactions-production-consideration/#feature-compatibility)。3.6 源库无法执行多文档事务，设置 `retryWrites=false` 也不会开启事务支持。

解析模式通常自行创建上游会话。对于可重试写和显式事务，它通过锁定版本的 v1 驱动特有的 `XSession` 接口保留应用的会话 UUID 和事务编号。驱动不保证 [`RunCommand` 对事务字段的处理行为](https://pkg.go.dev/go.mongodb.org/mongo-driver@v1.17.4/mongo#Database.RunCommand)。升级驱动或接入真实副本集前，请重新核对实际发送的协议命令。

### 切换写库时的事务

adapter 通过 `autocommit:false`、标准会话 UUID 和 int64 类型的 `txnNumber` 识别[事务命令](https://specifications.readthedocs.io/en/latest/transactions/transactions/#constructing-commands-within-a-transaction)。它在内存中跨连接记录最近最多 65,536 个账号与会话 UUID 组合的最后事务编号和切换代次。同一会话的命令都应发往同一实例。无法识别的事务、已淘汰的事务和重启前的事务都不能继续。事务读、`getMore`、游标清理和写入全部走写库。事务命令不会触发可重试写扫描。

- 仅调整读份额或切换预检失败时，原事务不受影响。一旦因切换写库暂停接受新的写入，正在执行的事务语句就会被中断。若客户端正处在两条语句之间，下一条续接命令（包括提交或中止）将收到错误 **251**。即使切换失败，这些事务也不会恢复。adapter 无法主动向空闲客户端发回响应，也无法保证源库立即清理事务状态。
- 带 `startTransaction:true` 的第一条语句与普通新写一起等待。窗口结束后，在选定写库执行一次，切换失败时就在原写库执行。重新发起事务需使用新事务编号，选定的服务器必须支持该事务。
- **已经发出的提交可能成功。** 提交被中断时返回错误 **11601**，重试前先到原写库核实结果。在途写入排空期间，缺少回执、写关注错误或 `UnknownTransactionCommitResult` 都会阻止普通切换。adapter 不会把提交改发到其他部署。强制切换需要承担旧库提交晚到的风险。

### 配置重载

**`POST /reload` 始终可用**，包括只有一个目标或未启用应用登录时。`/reload`、`/reload?force=true` 和 `/auth/users` 共用一个 HTTP 监听器和 `Authorization: Bearer …` 令牌。请妥善保管令牌，使用至少 16 个非空白字符组成的随机值。监听地址和令牌路径不能为空。无需单独设置重载令牌或开启重载功能。

修改 `-config` 指定的文件，用当前令牌发送空的 POST 请求。所有 YAML 设置都可以修改，启动时显式传入的命令行参数仍然优先。未指定 YAML 文件时，adapter 重新应用启动参数并读取令牌文件。轮换令牌时，替换文件内容或修改路径，用原令牌认证这次重载，后续请求再使用新令牌。如果编辑器通过重命名替换 YAML 文件，请挂载配置所在的**目录**。

| 变更 | 效果 |
| --- | --- |
| 增删目标、重命名、修改模式、URI、凭据、优先级或读份额 | 先准备新的连接池。复用未变的池，调整顺序后仍保留原游标。移除或替换连接池前应结束扫描。 |
| 日志、插件、超时、唤醒间隔或公布的地址 | 无需重启即可生效。下一次握手返回新地址。 |
| 应用登录策略或账号文件位置 | 下一条命令使用新策略。开启登录或更换账号表时请让客户端重新连接。 |
| 应用或 HTTP 监听地址 | 先绑定新地址，再停用旧监听器。后续使用新地址。迁移应用监听器会断开现有客户端，当前 HTTP 请求可在旧连接上完成。 |
| 写目标名称、主机列表、URI 协议或副本集名称 | 触发[写库切换流程](#在线切换写库)。即使名称不变，只要实际指向的部署发生上述变化也会触发。 |

普通更新不暂停写入，也不会因检测到可重试写而被拒绝。要延续已有事务，请保持应用入口和身份不变。配置解析、令牌加载、连接池初始化或地址绑定失败时，原配置继续生效。通过配置校验无法保证每个后端和用户都能连接，请检查 `/status` 并实测应用权限。并发的管理修改请求返回 HTTP 409。

### 安全扫描

**安全扫描只能发现部分风险。运维人员仍需核对每个应用实例、连接池、adapter 和其他写入方。** 扫描通过无法证明所有客户端都已关闭重试，也无法确认 CDC 已经追平。

第一项[安全检查](routing/safety.go)是 `retryable_writes`。平时应用可以使用[可重试写](https://specifications.readthedocs.io/en/latest/retryable-writes/retryable-writes/)，即使几小时后就计划切换。如果旧库写入成功但回执丢失，客户端对新库重试可能让同一操作生效两次。例如，CDC 已经复制了一次计数器递增，新库再次执行就会多计一次。

- adapter 无法看到应用连接串。它在非事务命令中观察到顶层 `txnNumber` 时，会标记该客户端连接，直到断开。首次发现和断开时都会发送非阻塞通知。后台汇总计数，不保存 BSON、凭据或会话 ID。即使多条通知合并，计数也会保留。
- 切换前，在**所有应用客户端**设置 `retryWrites=false`，替换旧连接池，核实尚未完成或结果不明的写入。没有固定的等待时长。曾发送可重试写的空闲连接在关闭前仍有标记。尚未发出该类命令的客户端、断开后仍打算重试的客户端和其他 adapter 实例都可能漏检。观察结果只保留在本实例内存中，重启后清空。
- 逐实例检查 `GET /status`。最近一次扫描结果见 `routing.safety_scan.blocked`，已标记连接数见 `routing.safety_scan.checks.retryable_writes`。普通切换会纳入尚未汇总的观察结果，其他重载会为下次切换保留记录。如果切换被拒绝，返回 HTTP 409，`check` 为 `retryable_writes`，原路由继续生效。切换期间新发现可重试写也会取消普通切换，让等待的写入回到旧库。
- `write_drain` 检查在切换期间生效。如果截止时旧写仍在执行，或等待期间出现结果不明的写入，普通切换返回 HTTP 409，`check` 为 `write_drain`。可查看 `in_flight` 和 `unconfirmed` 计数。仅存在在途写入不会阻止预检。
- 有权限的管理员可用 **`POST /reload?force=true`** 在单次请求中跳过以上两项检查。已有观察记录仍保留。认证、配置校验、重载互斥、候选库验证、切换窗口和已接入的 CDC 检查仍生效。即使旧写仍在执行或尚未确认，截止时也会切换。系统记录强制操作，成功响应包含 `forced`。**旧写可能比新写更晚完成，带来两库同时写入、变更遗漏和重复执行的风险。**

**用 `GET /compatibility` 查版本差异。** 两种模式都会按[已有规则](mirror/rules.go)检查经过 adapter 的请求，例如查询 `null` 或同时选取父字段和子字段。提示包含库、集合、命令和出现次数，方便定位业务代码。它只提示可能的差异，不会修改查询或阻止切换。没有提示也不能证明所有请求都兼容。记录保存在内存中，重启后清空。

## 在线切换写库

版本升级或跨库迁移时，应用通过固定入口持续服务。常规做法是源库和目标库都使用 `parse`。若要分阶段接入，可以先让兼容的源库使用 `forward`，把延迟、错误和业务结果与直连时的基线做对比。转发模式仍会检查命令、处理拓扑发现。跨机时，所有原始 TCP 连接（包括发现流量）都应经过有身份认证的加密隧道。解析目标和外部复制链路的两端都启用 TLS。管理 API 仅绑定回环或放在可信的 TLS 终止层之后。

| 当前写库 | 新写库 | 行为 |
| --- | --- | --- |
| `forward` | `parse` | 窗口内等待旧写完成，检查通过后到期切换。 |
| `parse` | 另一个 `parse` | 窗口内等待旧写完成，检查通过后到期切换。 |
| 任意模式 | 不同的 `forward` | 使用同样的检查和窗口。启用认证时，缺少有效原生登录的客户端需要重连。 |
| 不变 | 同一目标 | 普通变更立即生效。 |

1. **启动外部同步。** 旧库继续服务，由外部工具完成全量复制和持续的变更数据捕获（CDC）。试读前核对数据、索引、校验规则和复制延迟。确认 [MongoShake](https://github.com/alibaba/MongoShake) 或所选工具支持实际的源库与目标库版本。MongoDB 3.6 副本集可评估 MongoShake 的 `oplog` 读取方式。单机源库没有复制用的 oplog。
2. **分批接入。** 同步启动后即可将客户端逐批接到固定入口。保持 `write-target: legacy`，其他目标的读份额先设为零。检查[管理令牌](#配置重载)、应用账号和各库权限，排查绕过 adapter 的写入方。
3. **核对兼容性并试读。** 对照 `GET /compatibility` 和应用日志排查版本差异。确认数据追平后再[按比例试读](#读分流)，监控错误率和复制延迟。
4. **暂存新写并确认最终位点。** 关闭应用自动写重试，轮换连接池，结束已有事务，完成[安全检查](#安全扫描)。使用当前发布程序严格交接时，需在所有 adapter 上游统一暂存新写，阻止旁路写入，等待在途写完成。确认目标库已应用到源库最终复制位点。

   **切换并核实。** 将 `write-target` 改为 `upgraded`，所有目标的读份额设为零，发送空 POST 请求使配置生效。逐实例查询 `GET /status`，核对 `writer` 和 `routing.generation`。若结果不一致或响应丢失，继续暂存请求，先确认实际路由。切换和核验期间保持旧库到新库的 CDC 运行，继续暂存写入。

   ```sh
   printf 'Authorization: Bearer %s\n' "$(cat /etc/mongo-adapter/admin.token)" |
     curl --fail-with-body -X POST -H @- http://127.0.0.1:8080/reload
   curl -fsS http://127.0.0.1:8080/status
   ```

5. **反向同步、放行并验收。** 确认所有实例都选择新库，且旧库不再接收业务写入。核对数据，协调停止原方向的 CDC，按新库放行前的位点启用反向同步，避免循环复制。放行后观察应用错误、尾延迟和关键业务数据。保留旧库供已有游标取数。回切前重复上述交接流程，核实旧库已追平并具备写入条件。
6. **分批直连新库（可选）。** 逐批更新应用 URI 并重建连接池，核对读写结果。确认所有应用和定时任务都已直连，adapter 上没有剩余连接或在途请求后，即可停用 adapter。

### 切换窗口内的请求

[图 02B](architecture/use-cases/cutover.svg) 展示单个 adapter 的切换过程。客户端超时时间还需覆盖外部暂存请求和实际执行命令的时间。

adapter 验证完整配置，预先准备新监听器和目标连接池。候选库必须先报告有可写主节点，之后才会暂停向旧库发送新写入。

暂停时，开始按**新文件**中的 `switch-delay` 计时。已发出的普通写在原库完成。其他连接的工作协程在内存中暂存下一条写入。其他连接上的独立读可以继续，同一连接上的后续命令不能越过等待中的写入。例如，100 毫秒窗口内如果排空旧写耗时 60 毫秒，剩余检查只有 40 毫秒。检查通过后，在第 100 毫秒同时发布新写库和读分配方案，放行等待中的写入一次。

当窗口大于零时，可选的 [CDC 就绪检查回调](routing/plan.go)和第二次候选库探测都要在同一窗口内完成。普通切换在旧写完成后执行这两项检查。强制切换时，它们可能与旧写并行。窗口为零时，候选库验证和已配置的回调都在暂停前执行，普通切换还会确认检查期间写库一直空闲。

切换失败或取消时，原方案继续生效，等待的普通写回到旧库。[已中断的事务](#切换写库时的事务)不会恢复。普通写丢失回执时，adapter 不会自行重试。HTTP 控制请求为窗口外的工作额外预留 30 秒。并发重载返回 HTTP 409。若管理连接断开，请查询 `/status`。被拒绝的配置文件要在重启前恢复，启动时程序会重新读取该文件。

每条连接在内存中暂存当前请求，流水线中的后续数据使用常规的有界输入缓冲区。暂存请求无法在进程崩溃后恢复。客户端断开、超时、缓冲区耗尽、无回执写、上游故障和拓扑变化都可能影响请求。

**等待 100 毫秒无法证明 CDC 已经追平。** 当前版本没有接入 MongoShake 位点检查，回调只是 Go 代码中的扩展点。严格切换时，外部系统需统一拦截新写、核实最终复制位点，并查清结果不明的写入。探测成功或存在可写主节点都无法证明应用已获授权或复制已追平。每个 adapter 只协调自己的连接，多实例或其他写入方需要在外部统一协调。

## HTTP 监控

HTTP 监听器默认绑定回环地址。请限制监控接口的访问范围。GET 接口不要求令牌，不返回 URI 和请求正文。后台每 5 秒探测一次，超时为 3 秒。轮询状态不会触发数据库操作。

| 接口 | 结果 |
| --- | --- |
| `GET /health` | 写库健康时返回 HTTP 200，启动中、写库探测失败或关闭时返回 503。读库异常不影响写库的健康状态。 |
| `GET /status` | 返回运行时间、流量、`auth_enabled`、当前写库及按优先级排序的目标。每个目标包含 `primary`、`ok`、申请和实际读份额，以及初始读、回退和写库命令计数。 |
| `GET /compatibility` | 按出现频率排序的兼容性提示。 |
| `POST /reload` | 使用管理令牌重载完整配置。成功时返回路由状态。 |
| `POST /reload?force=true` | 认证方式相同，单次跳过重试和排空检查。其他检查通过时，到达配置的截止时间即切换。 |
| `PUT` 或 `POST /auth/users` | 使用管理令牌创建本地账号或轮换密码。未开启应用登录时返回 409。 |
| `DELETE /auth/users` | 使用管理令牌撤销本地账号。 |

迁移时关注 `routing.generation`、`switch_delay_ms`、`switching_to`、`in_flight`、`waiting` 和 `unconfirmed`。写库命令数包括出于谨慎而交给写库的 DDL 和未分类请求。累计的 `unconfirmed` 包括无回执的写入。排空期间新增的未知结果会阻止普通切换，历史上未确认的写入需要另行核实。外部 CDC 延迟也要单独监控。

## 测试

功能和边界测试使用模拟数据库。PyMongo 端到端测试连接的是真实的单机 MongoDB。生产环境中的副本集、迁移和灾备仍需单独验证。

[功能](#功能测试) · [边界与故障](#边界与故障测试) · [性能](#性能测试) · [PyMongo 端到端测试](#pymongo-端到端测试) · [Docker Compose](#docker-compose-冒烟测试) · [尚未验证](#尚未验证的场景)

### 功能测试

以下检查均已通过。默认 Go 测试在内存中模拟数据库。网络测试还会让真实客户端通过本机临时端口连接 adapter，由模拟数据库返回预设的响应。

| 功能 | 已检查的行为 |
| --- | --- |
| 驱动接入 | [官方 Go 驱动和 mgo](network/integration_test.go) 能首次连接、`ping` 和执行 `count`。Go 驱动还检查握手返回的地址。 |
| 旧协议和批量读写 | [旧式查询与写入](protocol/legacy_test.go)转换正确，[批量写入](protocol/command_test.go)保留错误详情，[响应 ID](protocol/server_test.go) 与请求对应。 |
| 读分流和切换 | [两种模式](network/routes_test.go)分别作为原写库，检查读比例、写入去向、切换后继续读取原游标，以及[重载后保留游标](live_test.go)。 |
| 登录和账号 | [两种模式下的 SCRAM-SHA-1 和 SCRAM-SHA-256](network/auth_test.go)、目标凭据优先级、按账号复用连接池、带认证切换和撤销账号。 |
| 会话和事务 | [可重试写](network/retry_test.go)保留会话标识和事务编号。[事务](network/transaction_test.go)可以跨连接继续，事务内的读写都发往写库。 |
| 兼容性与管理接口 | [兼容性规则](mirror/checker_test.go)识别字段投影、正则表达式和 `null` 等风险。[状态接口](status_test.go)和[配置重载](reload_test.go)分别检查健康状态、令牌与路由变更。 |

在仓库根目录运行以下命令。网络集成测试需要 Unix 环境，无需启动 MongoDB 或提供 Atlas 账号。

```sh
go build ./...
go vet ./...
go test -race -cover ./...
```

### 边界与故障测试

以下场景也在默认 Go 测试中通过，故障由测试程序模拟。

- **报文不完整或格式错误。** [网络层](network/server_test.go)检查拆包、粘包、慢客户端与非法长度。[协议层](protocol/command_test.go)检查重复或冲突的文档序列、非法 BSON 和更小的上游批次限制。
- **请求不应分流。** [路由规则](protocol/routing_test.go)检查事务、因果读和会写入数据的聚合管道，避免把这些操作分给读库。
- **写库来不及切换。** [切换窗口](routing/plan_test.go)覆盖旧写超时、取消和检查卡住。[安全扫描](routing/safety_test.go)检查可重试写与强制切换。[运行时重载](live_test.go)检查失败回退和等待中的写入。
- **事务或连接中断。** [事务测试](network/transaction_test.go)检查新事务排队、旧事务中断和提交结果不明。[模拟副本集](network/replica_test.go)检查主节点变化和丢失写入回执后的行为。

### 性能测试

以下测试在 macOS amd64、Go 1.27.4 上运行，使用模拟数据库。实际延迟还取决于网络距离、TLS、请求大小和并发量。

**经过 adapter 比直连多花多少时间？** 在版本 `5a6adc1` 上，[单目标解析测试](network/translation_latency_test.go)分别测量了 `count` 计数和每次插入 7 个小文档的 `insert`。每对请求交替安排直连和经过 adapter 的先后顺序，计算往返耗时之差。每轮先取中位数，下表列出 3 轮结果的中间值。

| 每轮请求 | 经过 adapter 增加的耗时 |
| --- | --- |
| 连续发送 400 对 | 计数 56 微秒，插入 57 微秒 |
| 每隔 100 毫秒发送一对，共 40 对 | 计数 221 微秒，插入 234 微秒 |

**并发查询与命令检查**（版本 `7d84af1`）

- **8 个客户端同时查询。** [本机回环测试](network/translation_latency_test.go)让模拟数据库每条查询耗时 20 毫秒。预热后测量 5 批，峰值并发为 8，收齐一批 8 个响应的中位时间为 **22.69 毫秒**。
- **识别可重试写。** [内存基准测试](protocol/routing_test.go)分别使用含 1 个和 1,000 个文档的写入报文。3 轮测量的中位数分别为 **99.46 和 100.1 纳秒/次**，均为零次堆分配。这里只检查命令字段，不包含网络传输和数据库写入。

```sh
go test -tags=e2e -count=3 -v -run '^TestTranslationLatency$' ./network
go test -tags=e2e -count=1 -v -run '^TestTranslationBurst$' ./network
go test -run '^$' -bench '^BenchmarkLiveCommandInspection$' -benchmem -benchtime=200ms -count=3 ./protocol
```

<details>
<summary>展开查看早期版本的单目标延迟和内存开销</summary>

以下历史测量早于路由与管理流程的统一。

[回环测试](network/translation_latency_test.go)使用一个 gnet 事件循环和常规驱动连接池，对接模拟主节点。8 个客户端同时连接、每次查询模拟 20 毫秒数据库处理时间时，峰值并发查询数从 **1 增至 8**，收齐 8 个响应的中位时间从 **173.73 毫秒降至 21.65 毫秒**。每轮先预热一批，再对 5 批请求计时。[并发测试](network/integration_test.go)还让一条查询等待另一连接完成，并验证只有一条连接的池如何处理取消。

下表每对请求的开销为代理往返时间减去直连往返时间，交替安排两者的先后顺序。数据取自 macOS amd64、Go 1.27.4 上 3 轮运行的中位数，未开启竞态检测或指标回调。空闲场景每组 40 对，间隔 100 毫秒。连续场景每组 400 对，每次只有一条命令在途。插入请求含 7 个小文档，较大的计数查询在 `$or` 下含 100 个条件。

| 请求 | `c399596` 的 P50 / P95 | 并发版 P50 / P95 | 并发版加 `-relay-idle-wake=250us` 的 P50 / P95 |
| --- | ---: | ---: | ---: |
| 空闲时计数 | 232 / 373 µs | 229 / 369 µs | 94 / 147 µs |
| 空闲时插入 | 257 / 403 µs | 240 / 376 µs | 85 / 170 µs |
| 连续计数 | 54 / 90 µs | 56 / 87 µs | 57 / 95 µs |
| 连续插入 | 64 / 101 µs | 57 / 91 µs | 57 / 91 µs |
| 连续计数，100 个条件 | 153 / 212 µs | 63 / 102 µs | 63 / 93 µs |

额外的工作协程调度可能略微增加小命令的延迟。另一项[内存驱动测试](protocol/translation_bench_test.go)测量了内嵌 100 个文档的插入操作，优化前耗时 140 µs、分配内存 1,300 次，优化后耗时 16 µs、分配 57 次。两项测试都不包含真实服务器执行、TLS 或广域网传输，不能据此承诺延迟上限为 50 µs。

```sh
go test -tags=e2e -count=3 -v -run '^TestTranslation((IdleWake)?Latency|Burst)$' ./network
go test -tags=e2e -count=1 -v -run '^TestTranslationCost$' ./protocol
```

</details>

### PyMongo 端到端测试

[历史测试报告](e2e/RESULTS.md)中，7 个 PyMongo 版本通过解析模式访问单机 MongoDB 8.0.38，**261 项检查全部通过**。表中的 3.6、4.0 等标记代表驱动年代，实际连接的数据库都是 8.0.38。

[测试脚本](e2e/pymongo_crud.py)核对增删改查后的数据、游标翻页、重复键、部分写入失败和 18 MiB 大批次等边界。该轮使用 `count` 命令，不执行聚合管道，也未覆盖转发模式、认证、TLS、事务或在线迁移。

在安装了本地 Docker 的 Unix 环境下，从仓库根目录运行全部矩阵或其中一个时期的客户端。测试程序优先使用 PATH 中的 [uv](https://docs.astral.sh/uv/)。找不到时，通过 `python3 -m pip` 将 uv 安装到本次运行的临时目录。

```sh
go test -tags=e2e -race -count=1 -timeout=25m -v -run '^TestPyMongoCRUD$' ./network
go test -tags=e2e -count=1 -v -run '^TestPyMongoCRUD$/^mongo3[.]6$' ./network
```

测试程序启动一个全新的 `mongo:8.0` 单机容器，使用临时存储，在回环地址发布随机端口，并将 gnet 代理绑定到 `127.0.0.1:0`。Python 只接收代理地址。测试清理时删除容器。首次运行可能下载镜像、Python 3.9 和 3.12 及驱动包。早期驱动可能需要从源码构建。

### Docker Compose 冒烟测试

仓库提供了[隔离环境脚本](e2e/compose_smoke.py)，可在安装了 Docker Compose 的机器上运行 `python3 e2e/compose_smoke.py`。脚本创建临时的 4.0 写库和 8.0 读库，检查两个 PyMongo 客户端在 adapter 重启前后的读写和状态接口。未配置 CDC 或读分流时，8.0 的订单集合应保持为空。这里列出的是脚本的检查项，尚无对应的本版通过记录。

如需手动运行 [Compose](compose.yaml)，将[示例配置](deploy/adapter.example.yaml)复制到 `deploy/local/adapter.yaml`，把 URI 占位符换成隔离的第二个目标。该负载要求全部读写都走 `legacy`，活动写库或读分配方案变化时会暂停。Compose 以只读方式挂载单个文件，请在宿主机就地修改文件，或改用目录挂载。默认情况下，adapter 在容器内的 `/var/lib/mongo-adapter/.mongo-adapter/admin.token` 创建管理令牌。

[只读比对工具](e2e/compare-soak/main.go)只适用于这套负载。比对前停止其他写入，并确认外部同步已经追平。

### 尚未验证的场景

- **真实客户端和部署。** 还需用实际的 Skynet 应用、Atlas、启用认证的副本集或分片集群核对兼容性。数据库侧 TLS、混合密钥交换和各账号的角色权限也需要在目标环境验证。
- **在线迁移与灾备。** 还需验证真实副本集上的事务隔离、可重试写去重、主节点故障、外部 CDC 追平、多实例切换和回切，并用生产规模的数据和负载测量延迟与吞吐量。

[旧版镜像测试报告](e2e/MIRROR.md)记录的是早期同步日志与回放机制。当前路由由外部工具同步数据，不能用该报告证明当前版本的跨库一致性或切换性能。

## 待办事项

- [ ] 支持应用通过 MongoDB 连接串指定读库，让分析任务或特定云上的应用定向读取。
- [ ] 跨目标比较同一条读请求的结果，考虑复制延迟的影响。
- [ ] 在开启认证的隔离副本集上[验证每个用户的角色权限](#尚未验证的场景)。
- [ ] 协调多个 adapter 实例切换写库。所有实例暂存新写、排空在途写后再检查最终 CDC 位点。统一确定新写库和路由代次后才放行。防止断连或重启的实例按旧配置写入原库。测试实例延迟、故障和重启时两个目标不会同时接收业务写入。

## 许可证

mongo-adapter 使用 [Apache License 2.0](LICENSE)。
