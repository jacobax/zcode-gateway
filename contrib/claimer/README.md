# contrib/claimer —— ZCode 套餐自动领取 sidecar

上游网关的「活动 → 领取」是纯手动的：面板里点一下，浏览器跑阿里云验证码，拿到
`X-Aliyun-Captcha-Verify-Param` 再提交。这个脚本把那一步自动化，**不改网关本体**，
只调用它的管理接口。

## 它做什么

每轮（默认每小时）：

1. 面板登录，列出全部账号（含被禁用的——禁用只影响转发，不影响领取）。
2. 逐个问 `/api/accounts/{id}/activities`，取可领套餐列表与验证码配置。
3. 对「列表里出现且未标记已领」的项：调本机 Chromium 跑官方 SDK 解出验证码 →
   `POST /api/accounts/{id}/claim`。
4. 按额度自动启停（见下节）。
5. 同一 (账号, 套餐) 命中 `1001–1005` 后按退避时长不再重试（默认 6 小时；窗口
   快关时缩短：3012/1004→20 分钟），避免反复解验证码。

## 新批次探测与告警

`claim_round.py --scan` 只探测活动横幅（不解码、不领取、不动启停）：见到没见过的
`planId` 就发一条 TG 告警并以**退出码 2** 结束，由 `scan_round.sh` 立刻触发一次
完整抢领轮（`--now`，不受领取时段限制）；退避到期的待领项（如 1004 满 20 分钟）
在领取时段内也以退出码 2 触发一轮补检（同行 magpie RECHECK / gakiyukr 30 分钟
补检的同义）；`--seed` 只把当前批次写进 `seen_plans.json` 打底，不告警（部署时用）。

告警里的活动内容**全部取自活动快照**，不写死：

```
zcode 新活动批次:
🆕 zcode-v3-start-plan-1204 · ZCODE WEEKEND BUILD [WEEKEND BUILD(周末)]
   GLM-5.4 100M Tokens（一次性） · 2026-12-04 23:00 到账
   窗口 2026-12-04 19:00 → 2026-12-05 12:00 · 可领 12/58 个号
将立即触发全池抢领（BUILD 批次窗口较长，这轮失败的还能补）
```

- 权益来自 `plans[].entitlements`（模型/额度/单位/周期）+ `effectiveAt`。上游没下发
  权益明细时退回 `description`，再没有就写「权益：上游未下发明细」——**不猜数字**。
  批次标签只标类型（`Start Plan` / `GLOBAL BUILD` / `WEEKEND BUILD`），不写额度，
  因为每期额度都在变（2026-12-04 的 WEEKEND BUILD 是 GLM-5.4 100M，不是 500M）。
- 末行的紧迫性按实际批次类型生成，`Start Plan` 才提「窗口短」。
- 退避按**快照里的真实 `endsAt`** 判（不靠 planId 命名猜）：窗口快关了
  （剩余 < `ZC_SHORT_WINDOW_HOURS`，默认 12 小时）或窗口已关，就别用 6 小时长退避
  ——1118/1119 两期就是被长退避挡在窗口外的（3012→20 分钟、1004→20 分钟）。
  窗口还长的 BUILD 系才用 6 小时长退避，免得高频重试白烧验证码。
  上游从 2026-11 起把新批次统一改名成 `zcode-v3-start-plan-<MMDD>`（连
  `-gb-`/`-wk-` 段都没有了），命名不可靠；2026-12-04 那期实测 `endsAt` 是
  12-07 09:00（3 天窗口），按新规则走 6 小时长退避。

TG 凭据走环境变量 `ZC_TG_TOKEN` / `ZC_TG_CHAT`，缺任一就只写日志。

## 额度启停策略

网关的选号只看 `enabled` 和冷却，**不看额度**；而上游对「没有套餐」的账号返回的是
HTTP 200 + `{"code":1005,"exceed quota limit"}`，网关不识别这个业务码，会原样透传给
客户端。所以没额度的账号必须从转发池里拿掉。

脚本按下面的规则维护这件事（`ZC_AUTO_MANAGE=1` 时生效）：

| 条件 | 动作 |
|---|---|
| 禁用中 + `remaining > 0` + 是脚本禁用的（或 lastError 带迁移标记） | 启用 |
| 启用中 + 额度数据新鲜（`source=api`，15 分钟内）+ `granted==0` 连续 2 轮 | 禁用 |
| 启用中 + `granted>0` 但 `remaining==0`（用光了） | **不动**，交给网关的 `ExhaustedUntil` |
| 人工禁用的账号（不在脚本的管辖名单里） | **不动** |

管辖名单存在 `/var/lib/zcode-claimer/quota_state.json` 的 `disabled_by_us` 里：
脚本自己禁用的会自动登记，人工禁用的不会。这样"我不想要这个号"和"这个号暂时没额度"
两种意图不会互相覆盖。
## 依赖

脚本本体只用 Python 标准库，但**验证码求解需要外部求解器**：

- `node`（≥ 18）
- 系统 Chromium（`/usr/bin/chromium`）
- `puppeteer-core`
- 一个能输出 `VERIFY_PARAM=<base64>` 的 `solver_pw.js` + 它加载的 `page.html`

求解器不在本仓库（第三方代码，未随仓库授权）。放置方式：

```
/opt/zcode-claimer/solver/
├── solver_pw.js      # 入参：node solver_pw.js <sceneId> <region> <prefix>
├── page.html         # solver_pw.js 用 file:// 加载的宿主页
└── node_modules/     # puppeteer-core
```

`solver_pw.js` 的契约：命令行三个位置参数 `scene region prefix`，成功时 stdout 打印
`VERIFY_PARAM=<verifyParam>`，失败非零退出。可参考社区实现
（dengyie/zcode2api 的 `captcha_node/solver_pw.js`）。

## 为什么必须用真浏览器

无浏览器的 happy-dom 路线（纯 JS 模拟 DOM 跑阿里云 SDK）在 2026-09 之后的上游
pe 虚拟机上会 stall（实测 `[pe-stall] pe.075.…`，退出码 2）。真浏览器路线稳定在
6–8 秒一次，峰值内存约 590MB——所以 `deploy/zcode-claimer.service` 里有
`MemoryMax=700M` 兜底。

## 配置

写在 `/etc/zcode-claimer.env`：

| 变量 | 默认 | 说明 |
|---|---|---|
| `ZC_PASSWORD` | 必填 | 面板密码 |
| `ZC_BASE` | `http://127.0.0.1:3000` | 网关地址 |
| `ZC_SOLVER_DIR` | `/opt/zcode-claimer/solver` | 求解器目录 |
| `ZC_MIN_AVAIL_MB` | `450` | 可用内存低于此值跳过本轮 |
| `ZC_MAX_SOLVES` | `8` | 单轮最多解几次验证码 |
| `ZC_REQUIRE_CLAIMABLE` | `0` | `1` = 只领 preview 标 `claimable=true` 的项 |
| `ZC_RETRY_SKIP_HOURS` | `6` | 失败缓存有效期（1001–1005 与 3012 都缓存） |
| `ZC_SHORT_WINDOW_HOURS` | `12` | 离活动窗口关闭不到这么多小时就一律短退避（3012→20 分钟、1004→20 分钟） |
| `ZC_TG_TOKEN` / `ZC_TG_CHAT` | 空 | 新批次告警的 Telegram 凭据；缺任一就只写日志 |
| `ZC_CLAIM_GAP_SEC` | `15` | 两次领取之间的间隔秒数；同一个出口 IP 连续领很容易吃 3012 |
| `ZC_RELAY_ROTATE_URL` | 空 | 本地中继的 `/rotate` 地址；设了就在每次 claim 前换一个出口 IP |
| `ZC_AUTO_MANAGE` | `1` | 按额度自动启停（旧名 `ZC_AUTO_ENABLE` 仍可用） |
| `ZC_EMPTY_ROUNDS` | `2` | 连续几轮查不到额度才禁用 |
| `ZC_NEW_ACCOUNT_GRACE_HOURS` | `24` | 新号导入后多少小时内不因「无额度」自动禁用（等 Start Plan 发放） |

## 已知的上游坑

- **`ok=true` 不等于额度到账**。claim 接口返回成功只代表请求被接受，额度要等
  `starts_at` 生效后才出现在 `billing/balance`。
- **`claimable` 不可信**。已领取的套餐在 preview 里可能仍标 `claimable=true`，
  重复领取返回 `1003 You have already claimed this plan`。
- **领取必须带 `X-Aliyun-Captcha-Verify-Region`**，漏掉会返回 `3007`。
- 直连上游 `billing/claim` 会因缺 `X-ZCode-*` 头返回 `3001 parameter error`，
  所以一律走网关的管理接口，别自己拼请求。
- **`3012` 是风控，不是业务错误**。同一个出口 IP 连续领取多个账号会开始回
  `账号或者网络环境存在异常`。脚本侧已经做了限速（`ZC_CLAIM_GAP_SEC`）、熔断
  （连续 3 次结束本轮）和缓存（6 小时内不重试），但这只是缓解——根治要换出口 IP，
  见 `OPERATIONS.md` 的「出口 IP 与风控」一节。
