#!/usr/bin/env python3
"""ZCode 套餐自动领取 sidecar —— 配合 Ciii-ATM/zcode-gateway 使用。

做四件事：
  1. 按额度自动启停：有额度（remaining>0）就启用回池；上游明确回了空余额
     （source=api-empty）且 granted==0，连续 N 轮就禁用，避免它被选号选中后
     给客户端返回 1005。source=local 表示没查成功，不据此禁用；
     source=api-pending 表示已领到但还没到生效时间，只等不禁。
  2. 领到≠能用：领取成功后再刷一次额度，确认真的到账才启用；部分活动有生效时间，
     没到账的记进 pending_activation，等后续轮次额度出现再自动启用。
  3. 逐个领取：对还没领到的逐条提交领取，验证码用本机 Chromium 跑官方 SDK。
  4. 记忆：同一 (账号, 套餐) 命中 1001–1005 / 3012 后 6 小时内不再重试。

关于领取出口：配置 ZC_RELAY_ROTATE_URL 后，每次领取前先换一个出口 IP，然后
**让 Chromium 也走同一个出口**去解验证码。阿里云的 captchaVerifyParam 绑 IP，
在 A 网解出来的 token 拿到 B 网去用，上游直接判 3012「账号或者网络环境存在异常」。
2026-11 实测：同一个号，solver 直连（VPS IP）+ 领取走中继 → 3012；solver 也走
中继、和领取同 IP → 成功。这也是为什么下面的顺序必须是「换出口 → 解验证码 → 领取」。

关于活动横幅：marketing/touch 是 **按出口 IP 下发**的。VPS 直连常常拿到
deliveries:[]（看起来像没有活动），换个住宅代理出口就有了。所以面板的
claimEgress 要设成 proxy/proxy_fallback，别用 direct_fallback——后者直连
一旦返回 200 就不会回退，活动页会一直空着。

关于 claimable：上游 preview 从 2026-11 起对多数号返回空 data，claimable 现在
改看 marketing 横幅上有没有 claim_zcode_plan 按钮。想保守可设 ZC_REQUIRE_CLAIMABLE=1。

用法：
  claim_round.py            正常跑一轮
  claim_round.py --dry-run  只报告，不解码不领取不启用
环境变量：
  ZC_BASE               默认 http://127.0.0.1:3000
  ZC_PASSWORD           面板密码（必填）
  ZC_SOLVER_DIR         默认 /opt/zcode-claimer/solver
  ZC_MIN_AVAIL_MB       低于该可用内存就跳过本轮，默认 450
  ZC_MAX_SOLVES         单轮最多解几次验证码，默认 0（不限；靠内存与 3012 熔断兜底）
  ZC_REQUIRE_CLAIMABLE  1 = 只领标记可领的（默认 0）
  ZC_RETRY_SKIP_HOURS   失败缓存有效期，默认 6（1001–1005 与 3012 都缓存）
  ZC_CLAIM_GAP_SEC      两次领取之间的间隔秒数，默认 15（防 3012 风控）
  ZC_RELAY_ROTATE_URL   本地中继的换 IP 接口，如 http://127.0.0.1:3129/rotate
  ZC_RELAY_PROXY_URL    中继的代理地址，solver 也走它（默认从上面那个推导）
  ZC_AUTO_MANAGE        1 = 按额度自动启停（默认 1，旧名 ZC_AUTO_ENABLE 仍可用）
  ZC_EMPTY_ROUNDS       连续几轮无额度才禁用，默认 2
  ZC_NEW_ACCOUNT_GRACE_HOURS  新号导入后多少小时内不因「无额度」自动禁用，默认 24
  ZC_ENABLE_AFTER_CLAIM  1 = 领到套餐后自动启用该账号（默认 1）
  ZC_DISABLED_MARKER    额外认这个 lastError 标记的禁用号（默认「迁移时停用」）
"""
import datetime
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request
import http.cookiejar

BASE = os.environ.get("ZC_BASE", "http://127.0.0.1:3000").rstrip("/")
PASSWORD = os.environ.get("ZC_PASSWORD", "")
# 单轮最多解几次验证码。默认不设限——真正的闸是「可用内存」和「连续 3012 熔断」，
# 再叠一个数字上限只会让 58 个号的小时轮要跑 8 小时。0 = 不限。
MAX_SOLVES = int(os.environ.get("ZC_MAX_SOLVES", "0"))
SOLVER_DIR = os.environ.get("ZC_SOLVER_DIR", "/opt/zcode-claimer/solver")
MIN_AVAIL_MB = int(os.environ.get("ZC_MIN_AVAIL_MB", "450"))
SOLVER_TIMEOUT = int(os.environ.get("ZC_SOLVER_TIMEOUT", "120"))
REQUIRE_CLAIMABLE = os.environ.get("ZC_REQUIRE_CLAIMABLE", "0") == "1"
CLAIM_GAP_SEC = float(os.environ.get("ZC_CLAIM_GAP_SEC", "15"))
# 3012 命中后换出口重试几次（每次重试都会换 IP 并重新解验证码）
CLAIM_3012_RETRIES = max(0, int(os.environ.get("ZC_3012_RETRIES", "2")))
RELAY_ROTATE_URL = os.environ.get("ZC_RELAY_ROTATE_URL", "")
# 中继本身的代理地址：solver 必须也走它，才能和领取同 IP（见 solve_captcha）。
# 默认从 ROTATE_URL 去掉 /rotate 得到，也可用 ZC_RELAY_PROXY_URL 单独指定。
RELAY_PROXY_URL = os.environ.get("ZC_RELAY_PROXY_URL", "")
if not RELAY_PROXY_URL and RELAY_ROTATE_URL:
    RELAY_PROXY_URL = RELAY_ROTATE_URL.rsplit("/rotate", 1)[0]
# 只在活动开放的那几个小时里真去领取。上游通常北京时间 19:00 开闸，19:03 那轮
# 抢名额，20:03 补首轮失败的号，21:03 兜住「晚一两个小时才开」的活动。
# 已经领到的号在本地比对后直接跳过，多排一轮几乎不花时间。
# 留空或 "*" = 不限时段。额度启停（manage_pass）不受影响，照常每小时跑。
CLAIM_WINDOW = os.environ.get("ZC_CLAIM_WINDOW", "19-21")
CLAIM_TZ = os.environ.get("ZC_CLAIM_TZ", "Asia/Shanghai")
# 领取出口模式，登录后从面板读。决定 solver 该不该也走中继（必须和领取同 IP）。
CLAIM_EGRESS = os.environ.get("ZC_CLAIM_EGRESS", "proxy")
CLAIM_TZ = os.environ.get("ZC_CLAIM_TZ", "Asia/Shanghai")
# 失败缓存有效期：命中 1001–1005 / 3012 后多久内不再重试（避免每小时重复解验证码）
RETRY_SKIP_HOURS = float(os.environ.get("ZC_RETRY_SKIP_HOURS", "6"))
# 离窗口关闭不到这么多小时就一律短退避（见 retry_until）：6 小时长退避适合
# 「错过还能等下一期」的 BUILD 系，窗口快关了就得贴着抢。
SHORT_WINDOW_HOURS = float(os.environ.get("ZC_SHORT_WINDOW_HOURS", "12"))
AUTO_MANAGE = os.environ.get("ZC_AUTO_MANAGE", os.environ.get("ZC_AUTO_ENABLE", "1")) == "1"
EMPTY_ROUNDS = max(1, int(os.environ.get("ZC_EMPTY_ROUNDS", "2")))
# 新号导入后上游可能还没发放 Start Plan（版本/出口闸门），这段时间不要因为
# 「granted==0」把号禁掉，否则换池当天池子直接清零。默认 24 小时。
try:
    NEW_ACCOUNT_GRACE_HOURS = max(0.0, float(os.environ.get("ZC_NEW_ACCOUNT_GRACE_HOURS", "24")))
except ValueError:
    NEW_ACCOUNT_GRACE_HOURS = 24.0
# 领到套餐后自动启用该账号：不管当初是谁禁用的（脚本/迁移/手动），
# 只要能领到就说明它又有产能了。
ENABLE_AFTER_CLAIM = os.environ.get("ZC_ENABLE_AFTER_CLAIM", "1") == "1"
DISABLED_MARKER = os.environ.get("ZC_DISABLED_MARKER", "迁移时停用")
DRY = "--dry-run" in sys.argv

# --scan: 只探测活动横幅（不解码/不领取/不动启停）。发现新批次时 TG 告警并以
#   退出码 2 结束，由 scan_round.sh 立即触发一次完整抢领轮。
# --now: 完整领取轮但跳过领取时段限制——新批次开闸不等人，19-21 点外也领。
# --seed: 把当前见到的 planId 记进 seen_plans.json 且不发告警（部署时打底）。
#
# 三类套餐要区分清楚（额度每期都会变，别在代码里写死——2026-12-04 那期
# 「ZCODE WEEKEND BUILD」实际发的是 GLM-5.4 100M，不是历史周末批次的 500M）：
#   Start Plan —— 新号起始批次，领取窗口只有几个小时，就是要解决的那个；
#   GLOBAL BUILD(工作日晚) / WEEKEND BUILD(周末) —— 一直能领。
# 真实权益（模型/额度/到账时间/窗口）由活动快照取，见 plan_content/fresh_alert。
# 退避按快照里的真实 endsAt 判：窗口快关了就短退避（3012→20 分钟、1004→1 小时，
# 1118/1119 两期就是被 6 小时挡在窗口里的），窗口还长的 BUILD 系才用 6 小时
# 长退避，免得对它高频重试浪费验证码。见 hours_left / retry_until。
SCAN = "--scan" in sys.argv
NOW = "--now" in sys.argv
SEED = "--seed" in sys.argv
SEEN_FILE = "seen_plans.json"  # 完整路径在 STATE_DIR 定义后补（见下）
TG_TOKEN = os.environ.get("ZC_TG_TOKEN", "")
TG_CHAT = os.environ.get("ZC_TG_CHAT", "")


def tg_send(text):
    """新批次告警。失败只写日志，绝不影响领取主流程。"""
    if not TG_TOKEN or not TG_CHAT:
        return
    try:
        data = json.dumps({"chat_id": TG_CHAT, "text": text}).encode()
        req = urllib.request.Request(
            "https://api.telegram.org/bot%s/sendMessage" % TG_TOKEN,
            data=data, headers={"Content-Type": "application/json"})
        urllib.request.urlopen(req, timeout=15)
    except Exception as e:
        say("    WARN: TG 通知失败 " + str(e)[:80])


def plan_class(plan_id, name=""):
    """按名称 + planId 里的 gb/wk 段分类（planId 全带 start-plan 前缀，不能只看前缀）。"""
    text = (name or "") + " " + (plan_id or "")
    if "GLOBAL BUILD" in text or "-gb-" in text:
        return "GLOBAL_BUILD"
    if "WEEKEND BUILD" in text or "-wk-" in text or text.rstrip().endswith("-wk"):
        return "WEEKEND_BUILD"
    if "start-plan" in text or "Start Plan" in text:
        return "START_PLAN"
    return "OTHER"


# 只标「批次类型」，不写死额度：写死的数字和真实权益对不上，会把运维带偏
# （2026-12-04 的 WEEKEND BUILD 是 GLM-5.4 100M，不是 500M）。
CLASS_LABEL = {
    "START_PLAN": "Start Plan(新号短窗口)",
    "GLOBAL_BUILD": "GLOBAL BUILD(工作日晚)",
    "WEEKEND_BUILD": "WEEKEND BUILD(周末)",
    "OTHER": "未知批次",
}


PERIOD_LABEL = {"one_time": "一次性", "daily": "每日", "weekly": "每周", "monthly": "每月"}


def _trim(v, digits):
    text = ("%." + str(digits) + "f") % v
    return text.rstrip("0").rstrip(".") or "0"


def fmt_amount(value):
    """额度按面板同一套单位缩写（100000000 → 100M），别让推送和面板对不上。"""
    try:
        v = float(value or 0)
    except (TypeError, ValueError):
        return "0"
    if v < 1000:
        return "%d" % int(v)
    if v < 1e6:
        return _trim(v / 1e3, 2 if v < 1e4 else 1) + "K"
    if v < 1e9:
        return _trim(v / 1e6, 2 if v < 1e7 else 1) + "M"
    return _trim(v / 1e9, 2) + "B"


def local_dt(ts):
    try:
        from zoneinfo import ZoneInfo
        return datetime.datetime.fromtimestamp(int(ts), ZoneInfo(CLAIM_TZ))
    except Exception:
        return datetime.datetime.fromtimestamp(int(ts))


def hhmm(ts):
    return local_dt(ts).strftime("%Y-%m-%d %H:%M") if ts else ""


def plan_content(plan):
    """把活动快照里的 plan 翻成一句人话：模型 + 额度 +（什么时候到账）。

    plan 是 /api/accounts/{id}/activities 的 plans[] 原始对象（网关已经把
    entitlements 归一成 model/amount/unit/period/effectiveAt）。上游没下发权益
    时退回 description，再没有就留空——宁可说「没下发明细」，也不猜一个数字。
    """
    parts = []
    effective = 0
    for item in plan.get("entitlements") or []:
        if not isinstance(item, dict):
            continue
        model = (item.get("model") or item.get("entitlementId") or "").strip() or "权益"
        period = (item.get("period") or "").strip()
        text = model + " " + fmt_amount(item.get("amount"))
        unit = (item.get("unit") or "").strip()
        if unit:
            text += " " + unit
        if period:
            text += "（" + PERIOD_LABEL.get(period, period) + "）"
        parts.append(text)
        if not effective and item.get("effectiveAt"):
            effective = int(item["effectiveAt"])
    if not effective and plan.get("effectiveAt"):
        effective = int(plan["effectiveAt"])
    text = " + ".join(parts) or (plan.get("description") or "").strip()
    if effective:
        verb = "到账" if effective > time.time() else "已生效"
        text = (text + " · " if text else "") + hhmm(effective) + " " + verb
    return text


def plan_window(plan):
    """活动本身的领取窗口（startsAt → endsAt），上游没给就省略。"""
    starts, ends = plan.get("startsAt") or 0, plan.get("endsAt") or 0
    if starts and ends:
        return "窗口 %s → %s" % (hhmm(starts), hhmm(ends))
    if starts:
        return "开始 %s" % hhmm(starts)
    if ends:
        return "截止 %s" % hhmm(ends)
    return ""


def urgent_tip(classes):
    """末行按实际批次类型说人话，不再无条件写「Start Plan 批次窗口短」。"""
    if "START_PLAN" in classes:
        return "将立即触发全池抢领（Start Plan 批次窗口短）"
    if classes & {"GLOBAL_BUILD", "WEEKEND_BUILD"}:
        return "将立即触发全池抢领（BUILD 批次窗口较长，这轮失败的还能补）"
    return "将立即触发全池抢领"


def fresh_alert(fresh, seen, stats, total):
    """新批次文案：批次标题 + 真实权益 + 窗口/可领号数，返回 (日志行, TG 文案)。"""
    blocks, log_parts, classes = [], [], set()
    for plan_id in fresh:
        info = seen.get(plan_id) or {}
        cls = info.get("cls")
        classes.add(cls)
        name = (info.get("name") or "").strip()
        head = "🆕 " + plan_id + (" · " + name if name else "") + \
               " [" + CLASS_LABEL.get(cls, "未知批次") + "]"
        content = (info.get("content") or "").strip() or "权益：上游未下发明细"
        counts = stats.get(plan_id) or {}
        meta = []
        if info.get("window"):
            meta.append(info["window"])
        meta.append("可领 %d/%d 个号" % (counts.get("claimable", 0), total))
        if counts.get("claimed"):
            meta.append("已领 %d" % counts["claimed"])
        blocks.append(head + "\n   " + content + "\n   " + " · ".join(meta))
        log_parts.append("%s [%s] %s %s" % (plan_id, CLASS_LABEL.get(cls, "未知批次"),
                                            name, content))
    alert = "zcode 新活动批次:\n" + "\n".join(blocks) + "\n" + urgent_tip(classes)
    return " | ".join(log_parts), alert


def hours_left(plan, now=None):
    """离这个批次的领取窗口关闭还有几小时（上游没给 endsAt 就返回 None）。"""
    ends = (plan or {}).get("endsAt") or 0
    if not ends:
        return None
    return (int(ends) - (time.time() if now is None else now)) / 3600.0


def retry_until(cls, code, upstream_next, now, plan=None):
    """失败缓存到期时间（同一个 (账号, 套餐) 在此之前不再试）。

    优先级：
      1. 上游给了名额恢复时间（1005 常带 next_at）——永远听上游的；
      2. 窗口已经关了——长退避，等下一期，别拿验证码去撞死活动；
      3. 窗口快关了（< ZC_SHORT_WINDOW_HOURS，默认 12）——短退避
        （3012→20 分钟、1004→20 分钟——同行都是 30 分钟一轮补检）,
        1118/1119 就是被 6 小时挡在窗口里的；
      4. 其余按批次类型：BUILD 系（按日/按周重复开）用默认 6 小时，其它用短退避。

    判定用活动快照里的真实 endsAt，不靠 planId 命名猜——上游从 2026-11 起把
    新批次统一改名成 zcode-v3-start-plan-<MMDD>（连 -gb-/-wk- 段都没了），
    命名不可靠；实测 2026-12-04 那期 endsAt 是 12-07 09:00（3 天窗口）。
    """
    if upstream_next:
        return int(upstream_next)
    short = {3012: 20 * 60, 1004: 20 * 60}
    left = hours_left(plan, now)
    if left is not None and left <= 0:
        return int(now + RETRY_SKIP_HOURS * 3600)
    if left is not None and left <= SHORT_WINDOW_HOURS:
        return int(now + short.get(code, 20 * 60))
    if cls in ("GLOBAL_BUILD", "WEEKEND_BUILD"):
        return int(now + RETRY_SKIP_HOURS * 3600)
    return int(now + short.get(code, RETRY_SKIP_HOURS * 3600))


def load_seen():
    try:
        return json.load(open(SEEN_FILE))
    except Exception:
        return {}


def save_seen(seen):
    try:
        os.makedirs(STATE_DIR, mode=0o700, exist_ok=True)
        tmp = SEEN_FILE + ".tmp"
        with open(tmp, "w") as f:
            json.dump(seen, f)
        os.replace(tmp, SEEN_FILE)
    except Exception as e:
        say("    WARN: seen_plans 写入失败 " + str(e)[:60])

LOG = os.environ.get("ZC_LOG", "/var/log/zcode-claimer.log")
STATE_DIR = os.environ.get("ZC_STATE_DIR", "/var/lib/zcode-claimer")
STATE_FILE = os.path.join(STATE_DIR, "attempts.json")
SEEN_FILE = os.path.join(STATE_DIR, SEEN_FILE)
SKIP_CODES = {1001, 1002, 1003, 1004, 1005, 3012}


def say(msg):
    line = f"[{time.strftime('%Y-%m-%d %H:%M:%S%z')}] {msg}"
    print(line, flush=True)
    try:
        with open(LOG, "a") as f:
            f.write(line + "\n")
    except Exception:
        pass


def trim_log():
    try:
        if os.path.exists(LOG) and sum(1 for _ in open(LOG)) > 3000:
            open(LOG, "w").writelines(open(LOG).readlines()[-1500:])
    except Exception:
        pass


def avail_mb():
    try:
        for line in open("/proc/meminfo"):
            if line.startswith("MemAvailable:"):
                return int(line.split()[1]) // 1024
    except Exception:
        pass
    return 10**6


def load_attempts():
    try:
        return json.load(open(STATE_FILE))
    except Exception:
        return {}


def save_attempts(state):
    try:
        os.makedirs(STATE_DIR, mode=0o700, exist_ok=True)
        tmp = STATE_FILE + ".tmp"
        with open(tmp, "w") as f:
            json.dump(state, f)
        os.replace(tmp, STATE_FILE)
    except Exception as e:
        say(f"    WARN: 失败缓存写入失败 {e}")


jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))


def api(method, path, body=None, timeout=60):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method,
                                 headers={"Content-Type": "application/json"})
    try:
        with opener.open(req, timeout=timeout) as r:
            raw = r.read().decode("utf-8", "replace")
            return r.status, (json.loads(raw) if raw.strip() else {})
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, {"raw": raw[:200]}
    except Exception as e:
        return 0, {"error": str(e)}


def captcha_usable(cap):
    """这次领取用的验证码配置（sceneId/region/prefix）。

    上游 configs.captcha.enabled=false 时不解码、也不带验证码头：同行
    （magpie claimNeedsCaptcha / TriDefender requiresClaimCaptcha）都是
    「enabled 不为 false 才解」，Go 面板路径（claimjob.go）也看 Enabled。
    字段缺省时按「要解」处理。
    """
    cap = cap or {}
    if cap.get("enabled") is False:
        return {}
    return cap


def solve_captcha(scene, region, prefix, proxy=""):
    """解验证码。

    proxy 必须和接下来领取用的出口是同一个 IP —— 阿里云的 captchaVerifyParam
    绑 IP，在 A 网解出来的 token 拿到 B 网去用，上游直接判 3012「账号或者网络
    环境存在异常」。2026-11 实测：同一个号，solver 直连（VPS IP）+ 领取走中继
    → 3012；solver 也走中继、和领取同 IP → 成功。
    """
    t0 = time.time()
    env = None
    if proxy:
        env = dict(os.environ)
        env["HTTP_PROXY"] = proxy
        env["HTTPS_PROXY"] = proxy
        env["NO_PROXY"] = ""
        env.pop("ALL_PROXY", None)
    try:
        p = subprocess.run(["node", "solver_pw.js", scene, region, prefix],
                           cwd=SOLVER_DIR, capture_output=True, text=True,
                           timeout=SOLVER_TIMEOUT, env=env)
    except subprocess.TimeoutExpired:
        say(f"    求解器超时（>{SOLVER_TIMEOUT}s）")
        return None
    for line in p.stdout.splitlines():
        if line.startswith("VERIFY_PARAM="):
            param = line[len("VERIFY_PARAM="):].strip()
            if len(param) >= 128:
                say(f"    求解成功 {len(param)}B 用时 {time.time() - t0:.1f}s")
                return param
    tail = (p.stdout or "")[-160:].replace("\n", " ") + (p.stderr or "")[-160:].replace("\n", " ")
    say(f"    求解失败 exit={p.returncode} {tail}")
    return None


def rotate_relay():
    """让中继换一个出口 IP。走直连（或没配中继）时什么也不做。"""
    if not RELAY_ROTATE_URL or not solver_proxy():
        return
    try:
        with urllib.request.urlopen(RELAY_ROTATE_URL, timeout=8) as r:
            ip = r.read().decode("utf-8", "replace").strip()
        say(f"    领取出口已切换 → {ip}")
    except Exception as e:
        say(f"    WARN: 切换出口失败 {e}")


QUOTA_STATE_FILE = os.path.join(STATE_DIR, "quota_state.json")


def load_quota_state():
    try:
        st = json.load(open(QUOTA_STATE_FILE))
    except Exception:
        st = {}
    st.setdefault("disabled_by_us", [])
    st.setdefault("empty_streak", {})
    return st


def save_quota_state(st):
    try:
        os.makedirs(STATE_DIR, mode=0o700, exist_ok=True)
        tmp = QUOTA_STATE_FILE + ".tmp"
        with open(tmp, "w") as f:
            json.dump(st, f, indent=2)
        os.replace(tmp, QUOTA_STATE_FILE)
    except Exception as e:
        say(f"    WARN: 额度状态写入失败 {e}")


def within_new_account_grace(account, now):
    """新号导入后的保护期：上游还没发放 Start Plan 时不要急着禁用。

    createdAt 来自面板 /api/accounts 的账号摘要（unix 秒）。拿不到或为 0 时
    保守返回 False，避免把老号误判成新号。
    """
    if NEW_ACCOUNT_GRACE_HOURS <= 0:
        return False
    try:
        created = int(account.get("createdAt") or 0)
    except (TypeError, ValueError):
        return False
    if created <= 0:
        return False
    age = now - created
    return 0 <= age < NEW_ACCOUNT_GRACE_HOURS * 3600

def manage_pass(accounts):
    """按额度自动启停，返回 (启用数, 禁用数)。

    启用：禁用中 + remaining>0 + （脚本自己禁用的 或 lastError 带迁移标记）。
    禁用：启用中 + 额度数据新鲜 + granted==0 + 连续 EMPTY_ROUNDS 轮。
          只处理 granted==0（压根没套餐）——granted>0 但 remaining==0 是"用光了"，
          网关自己会用 ExhaustedUntil 处理，脚本不插手，否则会和它打架。
    """
    if not AUTO_MANAGE:
        return 0, 0
    st = load_quota_state()
    known = {a["id"] for a in accounts}
    st["disabled_by_us"] = [i for i in st["disabled_by_us"] if i in known]
    # 领取成功但额度还没到账的号：等额度真到账了要能自动启用。
    st["pending_activation"] = [i for i in (st.get("pending_activation") or []) if i in known]
    pending = st["pending_activation"]
    streaks = st["empty_streak"]
    enabled = disabled = 0
    now = time.time()

    for a in accounts:
        aid = a["id"]
        label = a.get("label") or aid
        if not a.get("enabled"):
            # 网关的定时刷新会跳过禁用账号，额度会永远停在禁用那一刻；
            # 这里主动刷一次，否则"有额度就启用"永远触发不了。
            rst, rres = api("POST", f"/api/accounts/{aid}/refresh", {}, timeout=60)
            if rst == 200 and isinstance(rres.get("account"), dict):
                a = {**a, **rres["account"]}
            elif rst != 200:
                say(f"  {label}: 刷新额度失败 HTTP {rst} {str(rres)[:60]}")
        q = a.get("quota") or {}
        remaining = q.get("remaining", 0) or 0
        granted = q.get("granted", 0) or 0
        # api = 有余额；api-empty = 上游明确回了空列表（确实没套餐）；
        # api-pending = 已领到套餐但没到生效时间（effective_at 在未来）；
        # local = 没查成功，这时候不能据此禁用账号。
        source = q.get("source") or ""
        updated = q.get("updatedAt", 0) or 0
        fresh = (now - updated) < 900 and source in ("api", "api-empty")

        # 已领到、还没到生效时间：额度会在 effective_at 之后才到账。
        # 这不是「没产能」，既不该禁用，也还不能启用——记进 pending_activation
        # 等后续轮次额度真到账（remaining>0）再启用。
        pending_items = q.get("pending") or []
        if pending_items and remaining == 0:
            if aid not in pending:
                pending.append(aid)
                when = pending_items[0].get("effectiveAt") or 0
                when_text = time.strftime("%F %H:%M", time.localtime(when)) if when else "未知"
                say(f"  {label}: 已领到但还没生效（{len(pending_items)} 项，{when_text} 到账），等下一轮")
            streaks.pop(aid, None)
            continue

        if not a.get("enabled") and remaining > 0:
            ours = aid in st["disabled_by_us"]
            marked = bool(DISABLED_MARKER) and DISABLED_MARKER in (a.get("lastError") or "")
            if not (ours or marked or aid in pending):
                say(f"  {label}: 有额度 {remaining}，但禁用原因不是脚本/迁移，不动")
                continue
            if DRY:
                say(f"  {label}: [dry-run] 有额度 {remaining}，本该启用")
                continue
            code, res = api("PATCH", f"/api/accounts/{aid}", {"enabled": True}, timeout=30)
            if code == 200 and res.get("ok"):
                a["enabled"] = True
                enabled += 1
                if aid in st["disabled_by_us"]:
                    st["disabled_by_us"].remove(aid)
                if aid in pending:
                    pending.remove(aid)
                streaks.pop(aid, None)
                say(f"  {label}: 有额度 {remaining} → 已启用")
            else:
                say(f"  {label}: 启用失败 HTTP {code} {str(res)[:80]}")
            continue

        if a.get("enabled"):
            if fresh and granted == 0 and remaining == 0:
                if within_new_account_grace(a, now):
                    streaks.pop(aid, None)
                    say(f"  {label}: 新号未满 {NEW_ACCOUNT_GRACE_HOURS:g}h，暂不禁用（等 Start Plan 发放）")
                    continue
                streaks[aid] = streaks.get(aid, 0) + 1
                if streaks[aid] < EMPTY_ROUNDS:
                    say(f"  {label}: 无任何额度（{streaks[aid]}/{EMPTY_ROUNDS}），再观察一轮")
                    continue
                if DRY:
                    say(f"  {label}: [dry-run] 连续 {streaks[aid]} 轮无额度，本该禁用")
                    continue
                code, res = api("PATCH", f"/api/accounts/{aid}", {"enabled": False}, timeout=30)
                if code == 200 and res.get("ok"):
                    a["enabled"] = False
                    disabled += 1
                    if aid not in st["disabled_by_us"]:
                        st["disabled_by_us"].append(aid)
                    streaks.pop(aid, None)
                    say(f"  {label}: 连续 {EMPTY_ROUNDS} 轮无额度 → 已禁用")
                else:
                    say(f"  {label}: 禁用失败 HTTP {code} {str(res)[:80]}")
            else:
                streaks.pop(aid, None)

    st["empty_streak"] = streaks
    save_quota_state(st)
    return enabled, disabled


def fetch_claim_settings():
    """从面板读领取时段和出口模式。

    面板是唯一真相：改完不用再动 /etc/zcode-claimer.env、不用重启 timer。
    出口模式尤其重要——solver 必须和领取走同一个 IP，否则 captchaVerifyParam
    绑的 IP 对不上，上游判 3012。
    """
    global CLAIM_WINDOW, CLAIM_EGRESS
    status, res = api("GET", "/api/settings", timeout=20)
    if status != 200 or not isinstance(res, dict):
        return
    st = res.get("settings") or {}
    if st.get("claimWindow") is not None:
        CLAIM_WINDOW = str(st.get("claimWindow"))
    if st.get("claimEgress"):
        CLAIM_EGRESS = str(st.get("claimEgress"))


def solver_proxy():
    """解验证码时 Chromium 该走的出口，和领取的第一跳保持一致。"""
    if CLAIM_EGRESS in ("direct", "direct_fallback"):
        return ""
    return RELAY_PROXY_URL


def cron_field_match(field, value):
    """单段 cron 匹配：* / 数字 / a-b / 列表 / 带步长（*/n、a-b/n）。"""
    for part in str(field).split(","):
        part = part.strip()
        if not part:
            continue
        if part == "*":
            return True
        step = 1
        if "/" in part:
            body, _, step_s = part.partition("/")
            try:
                step = int(step_s)
            except ValueError:
                continue
            if step <= 0:
                continue
        else:
            body = part
        if body == "*":
            if value % step == 0:
                return True
            continue
        if "-" in body:
            lo_s, _, hi_s = body.partition("-")
            try:
                lo, hi = int(lo_s), int(hi_s)
            except ValueError:
                continue
        else:
            try:
                lo = hi = int(body)
            except ValueError:
                continue
        if lo <= value <= hi and (value - lo) % step == 0:
            return True
    return False


def cron_matches(spec, now):
    """5 段 cron（分 时 日 月 周）匹配；周字段 0=周日、1=周一 … 6=周六。"""
    fields = str(spec).split()
    if len(fields) != 5:
        return None
    minute, hour, dom, month, dow = fields
    if not cron_field_match(minute, now.minute):
        return False
    if not cron_field_match(hour, now.hour):
        return False
    if not cron_field_match(dom, now.day):
        return False
    if not cron_field_match(month, now.month):
        return False
    if not cron_field_match(dow, now.isoweekday() % 7):
        return False
    return True


def in_claim_window():
    """现在是不是活动开放时段。True 才真去解验证码领取。

    CLAIM_WINDOW 支持三种写法，按 CLAIM_TZ（默认北京时间）判定：
      1. 5 段 cron（推荐）——  "0 19-21 * * 1-5" = 周一到周五的 19/20/21 点整
      2. 旧的小时列表    ——  "19,20" 或 "19-21"
      3. "*"             ——  不限时段
    留空 = 不领取（定时轮次只做额度启停，不碰验证码）。
    """
    spec = (CLAIM_WINDOW or "").strip()
    if spec == "*":
        return True
    if not spec:
        return False
    try:
        from zoneinfo import ZoneInfo
        local = datetime.datetime.now(ZoneInfo(CLAIM_TZ))
    except Exception:
        local = datetime.datetime.now()
    if len(spec.split()) == 5:
        try:
            return bool(cron_matches(spec, local))
        except Exception:
            return False
    hours = set()
    for part in spec.replace(" ", "").split(","):
        if not part:
            continue
        try:
            if "-" in part:
                lo, hi = part.split("-", 1)
                for h in range(int(lo), int(hi) + 1):
                    hours.add(h % 24)
            else:
                hours.add(int(part) % 24)
        except ValueError:
            continue
    if not hours:
        return True
    return local.hour in hours

    return enabled, disabled


def main():
    trim_log()
    if not PASSWORD:
        say("ERROR: 未设置 ZC_PASSWORD")
        return 1
    status, res = api("POST", "/api/auth/login", {"password": PASSWORD}, timeout=20)
    if status != 200:
        say(f"ERROR: 面板登录失败 HTTP {status} {str(res)[:120]}")
        return 1
    # 时段以面板设置为准（登录后才能读），env 只作兜底
    fetch_claim_settings()

    status, res = api("GET", "/api/accounts")
    if status != 200:
        say(f"ERROR: 取账号列表失败 HTTP {status} {str(res)[:120]}")
        return 1
    accounts = res.get("items") or []
    on = sum(1 for a in accounts if a.get("enabled"))
    say(f"================ 领取轮开始（{len(accounts)} 个账号：启用 {on} / 禁用 {len(accounts)-on}，dry_run={DRY}）================")

    if SCAN:
        # 扫描轮只看横幅：不解码、不领取、不动额度启停
        woke, slept = 0, 0
    else:
        woke, slept = manage_pass(accounts)
    if woke or slept:
        say(f"  本轮额度启停：启用 {woke} 个、禁用 {slept} 个")

    # 领取只在活动开放时段做。额度启停（上面那步）照常每小时跑——否则
    # 23:00 额度到账、号要等到第二天 19:00 才被启用，白等 20 小时。
    # --scan 是「新批次探测器」：它的职责就是在 19-21 点之外发现开闸，
    # 发现后由 scan_round.sh 用 --now 立刻抢领。所以 scan 不能被领取时段挡住。
    if not DRY and not NOW and not SCAN and not in_claim_window():
        say(f"  当前不在领取时段（ZC_CLAIM_WINDOW={CLAIM_WINDOW or '不限'}，"
            f"按 {CLAIM_TZ}），本轮只做额度启停；需要立刻领取请用面板「领取」按钮")
        return 0

    attempts = load_attempts()
    now = time.time()

    seen = load_seen()
    fresh = {}
    stats = {}  # planId → 本轮见到它的号数/可领/已领，告警里报真实覆盖面
    todo, skipped, retry_due = [], 0, 0
    for a in accounts:
        aid, label = a.get("id"), a.get("label") or a.get("id")
        blocked_until = int(a.get("claimBlockedUntil") or 0)
        if blocked_until > now:
            say(f"  {label}: 名额未恢复，{int(blocked_until - now)}s 后再试，跳过")
            skipped += 1
            continue
        st, snap = api("GET", f"/api/accounts/{aid}/activities", timeout=60)
        if st != 200:
            say(f"  {label}: 活动查询失败 HTTP {st} {str(snap)[:100]}")
            continue
        cap = captcha_usable(snap.get("captcha"))
        for p in snap.get("plans") or []:
            plan_id = p.get("planId")
            if not plan_id:
                continue
            info = seen.get(plan_id)
            if not info:
                info = {"cls": plan_class(plan_id, p.get("name") or ""),
                        "name": p.get("name") or "",
                        "content": plan_content(p),
                        "window": plan_window(p),
                        "first": int(time.time())}
                seen[plan_id] = info
                fresh[plan_id] = 0
            if plan_id in fresh:
                fresh[plan_id] += 1
            ps = stats.setdefault(plan_id, {"claimable": 0, "claimed": 0})
            if p.get("claimed"):
                ps["claimed"] += 1
                continue
            if p.get("claimable"):
                ps["claimable"] += 1
            if REQUIRE_CLAIMABLE and not p.get("claimable"):
                continue
            prev = attempts.get(f"{aid}|{plan_id}")
            if prev and prev.get("code") in SKIP_CODES:
                # 上游给了 next_at 就按它退避，否则用固定的失败缓存时长
                deadline = prev.get("until") or (prev.get("ts", 0) + RETRY_SKIP_HOURS * 3600)
                if now < deadline:
                    skipped += 1
                    continue
                retry_due += 1
            # 把 plan 原始对象一起带进待领清单：退避要按它的真实 endsAt 算
            todo.append((aid, label, plan_id, p.get("name"),
                         cap.get("sceneId"), cap.get("region"), cap.get("prefix"), p))


    if fresh:
        save_seen(seen)
        log_line, alert = fresh_alert(fresh, seen, stats, len(accounts))
        say("  新批次: " + log_line)
        if not SEED:
            tg_send(alert)
    if SCAN:
        if fresh and not SEED:
            say("  scan: 发现新批次 → 退出码 2，触发抢领轮")
            return 2
        # 退避到期的待领项（例如 1004 未具资格 20 分钟后退避到期）：领取时段内也当
        # 「该跑一轮」的信号——同行（magpie RECHECK / gakiyukr 30 分钟补检）都是
        # 30 分钟一轮；我们只有整点一轮的话，21:03 拿到 1004 要等到 22:03 才重试。
        # 只在领取时段内这样触发：窗口外不为重试去解验证码（新批次 fresh 不受限）。
        if retry_due and not DRY and in_claim_window():
            say(f"  scan: {retry_due} 个退避到期的待领项（领取时段内）→ 退出码 2，触发抢领轮")
            return 2
        say("  scan: 无新批次")
        return 0
    if not todo:
        say(f"  本轮没有可领套餐（按失败缓存跳过 {skipped} 项）")
        return 0

    for t in todo:
        say(f"  可领：{t[1]} / {t[3]} ({t[2]})")
    if DRY:
        say(f"  dry-run：待领 {len(todo)} 项，跳过缓存 {skipped} 项")
        return 0

    mem = avail_mb()
    if mem < MIN_AVAIL_MB:
        say(f"  可用内存 {mem}MB < {MIN_AVAIL_MB}MB，本轮跳过（避免把机器压垮）")
        return 0

    claimed = failed = streak_3012 = 0
    for i, (aid, label, plan_id, name, scene, region, prefix, plan) in enumerate(todo):
        if MAX_SOLVES > 0 and i >= MAX_SOLVES:
            say(f"  已达单轮上限 {MAX_SOLVES} 次求解，剩余留到下一轮")
            break
        if i:
            # 同一个出口 IP 连续领取很容易触发上游风控（3012），拉开节奏
            time.sleep(CLAIM_GAP_SEC)
        say(f"  领取 {label} / {name} ({plan_id})")
        res = {}
        st, code = 0, None
        # 3012 大多是「这个出口 IP 脏」而不是账号问题：换个出口重试通常就过。
        # 同一出口反复试没意义，所以重试一定跟着换 IP。
        for try_no in range(CLAIM_3012_RETRIES + 1):
            if try_no:
                say(f"    3012 风控 → 换出口重试（{try_no}/{CLAIM_3012_RETRIES}）")
                time.sleep(CLAIM_GAP_SEC)
            # 顺序不能反：先换出口，再让 solver 用这个出口解验证码，最后用同一个
            # 出口领取。captchaVerifyParam 绑 IP，三步跨了网就是 3012。
            # 出口模式跟面板一致：直连模式下 solver 也必须直连。
            proxy = solver_proxy()
            rotate_relay()
            param = ""
            if scene and region and prefix:
                param = solve_captcha(scene, region, prefix, proxy=proxy)
                if not param:
                    st, code = 0, "solve-failed"
                    break
            else:
                # 上游没下发验证码配置时仍直接尝试（有的活动不校验验证码）
                say(f"  {label}: 无验证码配置，尝试不带验证码领取")
            body = {"planId": plan_id}
            if param:
                body["captchaVerifyParam"] = param
                body["captchaRegion"] = region
            st, res = api("POST", f"/api/accounts/{aid}/claim", body, timeout=120)
            code = res.get("code")
            if st == 200 and res.get("ok"):
                break
            if code != 3012:
                break
        code = res.get("code")
        if st == 200 and res.get("ok"):
            claimed += 1
            streak_3012 = 0
            attempts.pop(f"{aid}|{plan_id}", None)
            say(f"    ✅ 领取成功 {name}")
            if ENABLE_AFTER_CLAIM and not DRY:
                # 领到 ≠ 马上能用：部分活动有生效时间，成功领取后要等到某个时间点
                # 额度才到账。所以先刷新，确认真的拿到可用额度再启用；没到账就记进
                # pending_activation，交给后续轮次的 manage_pass 处理。
                rcode, rres = api("POST", f"/api/accounts/{aid}/refresh", {}, timeout=60)
                quota = {}
                if rcode == 200 and isinstance(rres.get("account"), dict):
                    quota = rres["account"].get("quota") or {}
                remaining = quota.get("remaining") or 0
                if remaining > 0:
                    ecode, eres = api("PATCH", f"/api/accounts/{aid}", {"enabled": True}, timeout=30)
                    if ecode == 200 and eres.get("ok"):
                        say(f"    ↳ 额度已到账（{remaining}）→ 已启用 {label}")
                        for item in accounts:
                            if item.get("id") == aid:
                                item["enabled"] = True
                        qstate = load_quota_state()
                        if aid in qstate["disabled_by_us"]:
                            qstate["disabled_by_us"].remove(aid)
                        pending = qstate.get("pending_activation") or []
                        if aid in pending:
                            pending.remove(aid)
                            qstate["pending_activation"] = pending
                        save_quota_state(qstate)
                    else:
                        say(f"    ↳ 启用失败 HTTP {ecode} {str(eres)[:60]}")
                else:
                    say("    ↳ 领取成功但额度尚未到账（活动可能有生效时间），下轮再检查")
                    qstate = load_quota_state()
                    pending = qstate.get("pending_activation") or []
                    if aid not in pending:
                        pending.append(aid)
                    qstate["pending_activation"] = pending
                    save_quota_state(qstate)
                    say("    ↳ 已刷新额度")
        else:
            if code == "solve-failed":
                # 求解失败不算账号的错，也不写缓存——下一轮还能再试
                failed += 1
                say("    ❌ 验证码求解失败，跳过（不写失败缓存）")
                continue
            failed += 1
            attempts[f"{aid}|{plan_id}"] = {
                "code": code, "ts": now, "msg": str(res.get("message"))[:80],
                "until": retry_until(plan_class(plan_id, name), code,
                                     res.get("nextAt"), now, plan),
            }
            say(f"    ❌ 领取失败 HTTP {st} code={code} msg={res.get('message')!r}")
            streak_3012 = streak_3012 + 1 if code == 3012 else 0
        save_attempts(attempts)
        if streak_3012 >= 3:
            say("  连续 3 个号都吃 3012，本轮提前结束（这些项 6 小时内不再重试）")
            break

    say(f"  本轮结束：成功 {claimed}，失败 {failed}，缓存跳过 {skipped}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
