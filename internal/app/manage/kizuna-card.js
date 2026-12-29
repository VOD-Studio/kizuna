// src/style.ts
var STYLE = (
  /* css */
  `
:host {
  --ac: var(--kizuna-accent, #8b86c9);
  --ink: var(--kizuna-ink, light-dark(#2f2a3a, #f1f1f4));
  --mut: var(--kizuna-muted, light-dark(#6b6478, #b4b4bf));
  --pa: var(--kizuna-paper, light-dark(#fff, #34363c));
  --sh: light-dark(oklch(from var(--ac) .86 calc(min(c, .12) * .45) h), oklch(from var(--ac) .4 calc(min(c, .12) * .35) h));
  --main: light-dark(oklch(from var(--ac) .45 min(c, .12) h), oklch(from var(--ac) .84 min(c, .09) h));
  --on: light-dark(#fff, #1d1e22);
  --tint: light-dark(oklch(from var(--ac) .93 calc(min(c, .12) * .22) h), oklch(from var(--ac) .42 calc(min(c, .12) * .3) h));
  --ft: light-dark(color-mix(in oklab, var(--main) 72%, var(--ink)), oklch(from var(--ac) .86 calc(min(c, .12) * .4) h));
  --fill: color-mix(in srgb, var(--ink) 6%, var(--pa));
  --ok: light-dark(#1f7a4d, #7fd6a6);
  --no: light-dark(#b3352b, #ff9f96);
  --off: light-dark(#8f889c, #8a8b95);
  display: block;
  width: 100%;
  min-width: min(100%, 300px);
  max-width: 380px;
  font-family: var(--kizuna-font, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif);
  font-size: 15px;
  line-height: 24px;
  color: var(--ink);
}
:host([hidden]) { display: none; }
:host([wide]) { max-width: none; }
:host([theme="light"]) { color-scheme: light; }
:host([theme="dark"]) { color-scheme: dark; }
* { box-sizing: border-box; margin: 0; padding: 0; }
ul { list-style: none; }
button, input, textarea { font: inherit; color: inherit; border: 0; background: none; }
button { cursor: pointer; -webkit-tap-highlight-color: transparent; }
:focus-visible { outline: 2px solid var(--ink); outline-offset: 2px; }
.card { padding: 5px 5px 0; border-radius: 22px; background: var(--sh); }
.card.danger {
  --sh: light-dark(#f8d9d5, #55322f);
  --main: light-dark(#b3352b, #ff9f96);
  --tint: light-dark(#fbe6e3, #55403f);
  --ft: light-dark(#8d2f27, #f3bdb7);
}
.paper { padding: 16px; border-radius: 17px; background: var(--pa); box-shadow: 0 1px 1px rgb(25 20 45 / .06), 0 10px 22px -12px rgb(25 20 45 / .22); }
.foot { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 34px; padding: 7px 13px; font-size: 12px; line-height: 18px; color: var(--ft); }
.foot span { min-width: 0; overflow-wrap: break-word; }
.foot span:last-child { flex: none; }
.cover { display: block; width: calc(100% + 20px); height: 116px; margin: -10px -10px 14px; border-radius: 11px; object-fit: cover; background: var(--fill); }
.head { display: flex; align-items: center; gap: 12px; }
.head > div { flex: 1; min-width: 0; }
h3 { font-size: 17px; line-height: 25px; font-weight: 600; text-wrap: pretty; overflow-wrap: break-word; }
.sub { margin-top: 3px; color: var(--mut); font-size: 14px; line-height: 21px; overflow-wrap: break-word; }
.face { display: grid; place-items: center; flex: none; width: 52px; height: 52px; border-radius: 50%; object-fit: cover; background: var(--tint); color: var(--main); font-size: 19px; font-weight: 600; }
.face.square { border-radius: 12px; }
.tag { display: inline-flex; align-items: center; height: 24px; margin-bottom: 8px; padding: 0 9px; border-radius: 8px; background: var(--tint); color: var(--main); font-size: 13px; font-weight: 600; }
.note { margin-top: 12px; padding: 10px 13px; border-radius: 13px; background: var(--fill); font-size: 14px; line-height: 22px; overflow-wrap: break-word; }
.say { margin-top: 12px; overflow-wrap: break-word; }
.say small { display: block; font-size: 13px; line-height: 19px; color: var(--mut); }
dl { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 5px 16px; margin-top: 12px; font-size: 14px; }
dt { max-width: 7em; color: var(--mut); }
dd { overflow-wrap: break-word; white-space: pre-wrap; }
dd.long, dt.long { grid-column: 1 / -1; max-width: none; }
dd.long { max-height: 118px; padding-bottom: 20px; overflow-y: auto; scrollbar-width: thin; mask: linear-gradient(#000 calc(100% - 26px), #0003); }
.group { margin-top: 10px; }
.check { display: flex; align-items: center; gap: 12px; width: 100%; min-height: 46px; padding: 6px 0; text-align: left; }
.check > i { display: grid; place-items: center; flex: none; width: 34px; height: 34px; border-radius: 11px; background: var(--tint); color: var(--main); }
.check > b { flex: 1; min-width: 0; font-weight: 500; overflow-wrap: break-word; }
.check small { display: block; margin-top: 2px; font-size: 13px; line-height: 19px; font-weight: 400; color: var(--mut); }
.box { display: grid; place-items: center; flex: none; width: 22px; height: 22px; border-radius: 7px; box-shadow: inset 0 0 0 1.5px var(--off); color: transparent; }
[aria-checked="true"] > .box { background: var(--main); color: var(--on); box-shadow: none; }
.check[aria-checked="false"] > i { opacity: .5; }
.pick { margin-top: 14px; font-size: 14px; color: var(--mut); }
.pick > div { display: flex; flex-wrap: wrap; gap: 3px; margin-top: 6px; padding: 3px; border-radius: 22px; background: var(--fill); }
.pick button { flex: 1 0 auto; min-width: 25%; min-height: 38px; padding: 0 12px; border-radius: 19px; color: var(--ink); }
.pick button[aria-checked="true"] { background: light-dark(var(--pa), color-mix(in srgb, var(--ink) 20%, var(--pa))); font-weight: 600; box-shadow: 0 1px 4px rgb(25 20 45 / .18); }
.switch { display: flex; align-items: center; justify-content: space-between; gap: 12px; width: 100%; min-height: 44px; margin-top: 8px; text-align: left; }
.switch > span { flex: 1; min-width: 0; font-size: 14px; line-height: 21px; overflow-wrap: break-word; }
.switch > i { position: relative; flex: none; width: 44px; height: 26px; border-radius: 13px; background: var(--off); transition: background-color .15s; }
.switch > i::before { content: ""; position: absolute; left: 3px; top: 3px; width: 20px; height: 20px; border-radius: 50%; background: var(--pa); transition: transform .2s; }
.switch[aria-checked="true"] > i { background: var(--main); }
.switch[aria-checked="true"] > i::before { transform: translateX(18px); }
.delegates { margin-top: 14px; padding: 12px 14px 4px; border-radius: 14px; background: var(--fill); }
.delegates-head { margin-bottom: 8px; font-size: 13px; line-height: 19px; font-weight: 600; color: var(--ink); overflow-wrap: break-word; }
.delegates-head small { display: block; margin-top: 2px; font-size: 12px; line-height: 18px; font-weight: 400; color: var(--mut); }
.delegates-list { border-top: 1px solid color-mix(in srgb, var(--ink) 8%, transparent); }
.delegates .switch { min-height: 42px; margin-top: 0; padding: 6px 0; border-top: 1px solid color-mix(in srgb, var(--ink) 7%, transparent); }
.delegates .switch:first-child { border-top: 0; }
.delegates .switch > span { font-weight: 500; }
.delegates .switch.off { opacity: .55; }
.delegates .switch > i { width: 40px; height: 24px; border-radius: 12px; }
.delegates .switch > i::before { width: 18px; height: 18px; }
.delegates .switch[aria-checked="true"] > i::before { transform: translateX(16px); }
.field { display: block; margin-top: 14px; font-size: 14px; color: var(--mut); }
.field > span { display: flex; align-items: center; gap: 8px; margin-top: 6px; }
.field input, .field textarea { display: block; width: 100%; min-height: 44px; padding: 10px 13px; border-radius: 13px; background: var(--fill); font-size: 16px; line-height: 24px; color: var(--ink); }
.field textarea { height: 116px; resize: vertical; }
.field input[type="number"] { max-width: 9em; }
.acts { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; margin-top: 16px; }
:host([wide]) .acts { grid-template-columns: repeat(2, minmax(0, 150px)); justify-content: end; }
.go { min-height: 44px; padding: 6px 14px; border-radius: 22px; background: var(--fill); font-weight: 600; text-align: center; transition: background-color .15s; }
.go:hover { background: color-mix(in srgb, var(--ink) 11%, var(--pa)); }
.go.yes { background: var(--main); color: var(--on); }
.go.yes:hover { background: color-mix(in oklab, var(--main) 88%, var(--ink)); }
.go:disabled { opacity: .55; cursor: default; }
.acts.one { grid-template-columns: 1fr; margin: 12px 0 2px 4px; }
.error { margin-top: 10px; font-size: 14px; line-height: 22px; color: var(--no); overflow-wrap: break-word; }
.error:empty { display: none; }
.line .paper { padding: 12px 14px 12px 12px; }
.line .head { align-items: center; gap: 12px; }
.line .mark { margin-top: 0; }
.line .tag { display: block; height: auto; margin: 0 0 2px; padding: 0; background: none; font-size: 12px; line-height: 18px; font-weight: 500; color: var(--mut); }
.line .face { width: 44px; height: 44px; margin-top: 2px; font-size: 17px; }
.line h3 { font-size: 15px; line-height: 22px; }
.line .sub { margin-top: 3px; font-size: 13px; line-height: 19px; }
.dim .face { filter: grayscale(1); opacity: .6; }
.mark { display: grid; place-items: center; flex: none; width: 28px; height: 28px; border-radius: 50%; background: var(--fill); color: var(--mut); }
.mark.ok { background: color-mix(in srgb, var(--ok) 15%, var(--pa)); color: var(--ok); }
.mark.bad { background: color-mix(in srgb, var(--no) 14%, var(--pa)); color: var(--no); }
.mark.wait { background: none; }
.mark.wait::before { content: ""; width: 20px; height: 20px; border-radius: 50%; border: 2.5px solid currentColor; border-top-color: transparent; animation: spin .7s linear infinite; }
@keyframes spin { to { transform: rotate(1turn); } }
.fallback { padding: 10px 14px; border-radius: 16px; background: var(--fill); overflow-wrap: break-word; }
@media (prefers-reduced-motion: reduce) { * { transition: none !important; } .mark.wait::before { animation-duration: 2.4s; } }
`
);

// src/types.ts
var CARD_VERSION = 1;

// src/view.ts
var FILLABLE = /* @__PURE__ */ new Set(["checks", "choice", "switch", "number", "input"]);
var KNOWN = /* @__PURE__ */ new Set([...FILLABLE, "text", "fields"]);
var fillable = (b) => FILLABLE.has(b.type);
function supported(card) {
  return !!card && card.version === CARD_VERSION && (card.kind === "grant" || card.kind === "confirm") && Array.isArray(card.blocks) && card.blocks.every((b) => KNOWN.has(b.type) && (!fillable(b) || !!b.id)) && Array.isArray(card.actions) && card.actions.every((a) => a.id === "approve" || a.id === "reject") && !!card.answerers;
}
var domainOf = (address) => address.slice(address.lastIndexOf("@") + 1);
var localOf = (address) => address.slice(0, Math.max(address.lastIndexOf("@"), 0)) || address;
function person(address, resolve) {
  const p = resolve?.(address);
  return { name: p?.name || localOf(address), avatar: p?.avatar, site: p?.site || domainOf(address) };
}
var glue = (name, rest) => /[\w.)]$/.test(name) ? `${name} ${rest}` : `${name}${rest}`;
function canAnswer(card, viewer) {
  if (!viewer) return false;
  if (card.kind === "confirm" && card.answerers.site_admin && viewer.user === card.requested_by) return false;
  if (viewer.canAnswer || card.answerers.users?.includes(viewer.user)) return true;
  return !!viewer.siteAdmin && !!card.answerers.site_admin && domainOf(viewer.user) === card.answerers.site_admin;
}
function canWithdraw(card, bot, viewer) {
  if (!viewer || card.kind !== "grant") return false;
  return viewer.user === card.requested_by || !!viewer.siteAdmin && domainOf(viewer.user) === domainOf(bot);
}
function defaults(card) {
  const out = {};
  for (const b of card.blocks) if (fillable(b) && b.id && b.value !== void 0) out[b.id] = b.value;
  return out;
}
function invalid(card, values) {
  for (const b of card.blocks) {
    if (!fillable(b) || !b.id) continue;
    const v = values[b.id];
    if (b.type === "checks" && !(Array.isArray(v) && v.length)) return "至少选一项";
    if (b.type === "number") {
      if (typeof v !== "number" || !Number.isFinite(v)) return `“${b.label}”要填数字`;
      if (b.min != null && v < b.min) return `“${b.label}”不能小于 ${b.min}`;
      if (b.max != null && v > b.max) return `“${b.label}”不能大于 ${b.max}`;
    }
    if (b.type === "input" && b.max_length && [...String(v ?? "")].length > b.max_length) return `“${b.label}”最多 ${b.max_length} 字`;
  }
  return "";
}
function moment(at, now) {
  const d = new Date(at);
  const time = `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
  return d.toDateString() === new Date(now).toDateString() ? time : `${d.getMonth() + 1} 月 ${d.getDate()} 日 ${time}`;
}
function functionNames(card, picked) {
  const options = card.blocks.find((b) => b.type === "checks" && b.id === "functions")?.options ?? [];
  return options.filter((o) => !Array.isArray(picked) || picked.includes(o.id)).map((o) => o.text);
}
function lead(card) {
  const b = card.kind === "confirm" ? card.blocks.find((x) => x.type === "fields") : void 0;
  const item = b?.items?.length === 1 ? b.items[0] : void 0;
  return item && !item.at && [...item.value].length <= 40 && !item.value.includes("\n") ? b : void 0;
}
function cardView(card, bot, viewer, resolve, now) {
  const called = (address) => address ? person(address, resolve).name : "";
  const name = called(bot);
  const mine = !!viewer && viewer.user === card.requested_by;
  const answerer = canAnswer(card, viewer);
  const result = card.result;
  let status = result?.status ?? "pending";
  if (status === "pending" && now >= Date.parse(card.expires_at)) status = "expired";
  const by = result?.answered_by;
  const did = (what) => viewer && by === viewer.user ? `你${what}` : by ? glue(called(by), what) : `站长${what}`;
  const asked = mine ? "你发起的" : card.requested_by ? glue(called(card.requested_by), "发起的") : `来自 ${person(bot, resolve).site}`;
  const footRight = result?.at ? moment(result.at, now) : "";
  const line = (v) => ({
    layout: "line",
    tag: card.kind === "grant" ? "权限申请" : "执行确认",
    sub: "",
    footLeft: asked,
    footRight,
    ...v
  });
  const join = (...parts) => parts.filter(Boolean).join("，");
  if (card.kind === "confirm") {
    const asker2 = called(card.requested_by) || "发起人";
    if (card.answerers.site_admin && (status === "pending" || status === "answering")) {
      const owner2 = viewer && domainOf(viewer.user) === card.answerers.site_admin ? "站长" : "对方站长";
      const judge2 = card.answerers.users?.length ? `群主或${owner2}` : owner2;
      if (status === "answering") {
        return line({ tag: "单次审批", title: "已答复，等待最终结果", sub: "本人确认后才能执行", mark: "wait", footLeft: asked });
      }
      return line({
        tag: "单次审批",
        layout: answerer ? "open" : "line",
        title: answerer ? card.title : card.title.replace(/[？?]$/, ""),
        sub: answerer ? `${glue(asker2, "发起")}，不会授予长期权限` : `等${judge2}审批，还没有执行`,
        footLeft: "批准后仍须发起人确认",
        footRight: `${moment(card.expires_at, now)} 前`
      });
    }
    const plain = card.title.replace(/[？?]$/, "");
    const fn2 = card.function ?? "";
    const kept = fn2 ? `${glue(name, "的")}${fn2}权限仍保留` : `${glue(name, "的")}权限仍保留`;
    switch (status) {
      case "pending": {
        const right = `${moment(card.expires_at, now)} 前`;
        const item = lead(card)?.items?.[0];
        return answerer ? line({ layout: "open", title: card.title, sub: item ? `${item.label}：${item.value}` : "", footLeft: glue(`等${asker2}`, "确认"), footRight: right }) : line({ title: plain, sub: `${glue(`等${asker2}`, "确认")}，还没有执行`, footLeft: glue(`只有${asker2}`, "能确认"), footRight: right });
      }
      case "answering":
        return line({ title: card.subject ? `正在${card.subject}` : "正在执行", sub: card.subject ? "还没有完成" : plain, mark: "wait", footLeft: did("确认的") });
      case "done":
        return line({
          title: result?.note || (card.subject ? `已${card.subject}` : "已经完成"),
          mark: "ok",
          footLeft: did("确认的"),
          sub: result?.effect_until ? `${moment(result.effect_until, now)} 解除` : result?.note || card.subject ? "" : plain
        });
      case "failed":
        return line({ title: !fn2 ? "没有做成" : fn2.length > 3 ? `${fn2}没有成功` : `没有${fn2}成功`, sub: `${result?.note || plain}。${glue(name, "的")}权限仍保留`, mark: "bad", footLeft: did("确认的") });
      case "rejected":
        return line({ title: `这次没有${fn2 || "执行"}`, sub: kept, mark: "no", dim: true, footLeft: did("点了算了") });
      case "expired":
        return line({
          title: `确认已过期，没有${fn2 || "执行"}`,
          sub: `权限仍保留，需要时${glue(`请${asker2}`, "重新")} @${name}`,
          mark: "late",
          dim: true,
          footLeft: "没人确认",
          footRight: footRight || moment(card.expires_at, now)
        });
      default:
        return line({ title: `没有${fn2 || "执行"}`, sub: result?.note || "这次操作已经取消", mark: "no", dim: true });
    }
  }
  const all = functionNames(card);
  const list = all.join("、");
  const here = !!viewer && domainOf(viewer.user) === card.answerers.site_admin;
  const owner = here ? "站长" : "对方站长";
  const judge = card.answerers.users?.length ? `群主或${owner}` : owner;
  const place = card.scope === "room" ? "本群" : card.scope === "site" ? "全部聊天室" : "";
  const plan = card.continue;
  const fn = all.length === 1 ? all[0] : "";
  const undone = plan && fn ? `没有${fn}` : "";
  const asker = called(plan?.asked_by) || called(card.requested_by) || "发起人";
  switch (status) {
    case "pending": {
      const until = `${moment(card.expires_at, now)} 前`;
      if (answerer) {
        const next = plan && fn ? now < Date.parse(plan.until) ? `${moment(plan.until, now)} 前授权，会接着办这次${fn}${plan.confirm ? `，执行前再请${glue(asker, "确认")}` : ""}。` : `原来的${fn}要求已过期。现在授权只对以后有效，不会补做这次${fn}。` : void 0;
        return line({
          layout: "open",
          title: card.title,
          sub: `只授予权限，不会立刻${fn || "执行"}`,
          note: next,
          extra: canWithdraw(card, bot, viewer) ? "withdraw" : void 0,
          footLeft: `来自 ${person(bot, resolve).site}`,
          footRight: `${until}答复`
        });
      }
      return line({
        title: `等${judge}授权`,
        sub: [place, list].filter(Boolean).join(" · "),
        footRight: until,
        extra: canWithdraw(card, bot, viewer) ? "withdraw" : void 0
      });
    }
    case "answering":
      return line({ title: "正在处理", sub: list, mark: "wait" });
    case "approved": {
      const given = functionNames(card, result?.values?.functions);
      const until = result?.expires_at;
      if (until && now >= Date.parse(until)) {
        return line({ title: "权限已到期", sub: `${glue(name, "不能再")}${place && `在${place}`}使用：${given.join("、")}`, mark: "late", dim: true, footLeft: did("授权"), footRight: `${moment(until, now)} 到期` });
      }
      const single = given.length === 1;
      const delegated = result?.values?.functions;
      const delegatedNames = Array.isArray(delegated) ? functionNames(card, delegated.filter((id) => result?.values?.[`delegate.${id}`] === true)) : [];
      const automatedNames = Array.isArray(delegated) ? functionNames(card, delegated.filter((id) => result?.values?.[`auto.${id}`] === true)) : [];
      const delegation = delegatedNames.length ? `已委托 ${domainOf(bot)} 站长指挥：${delegatedNames.join("、")}` : "";
      const automation = automatedNames.length ? `已允许自动守护规则执行：${automatedNames.join("、")}` : "";
      const late = !!plan && !!result?.at && Date.parse(result.at) >= Date.parse(plan.until);
      return line({
        title: late ? "权限已获批，原操作已过期" : single ? `已授予${place}「${given[0]}」权限` : `已授予${place} ${given.length} 项权限`,
        sub: join(late ? `${undone}。仍需要的话，${glue(`请${asker}`, "重新")} @${name}` : plan && fn ? `不等于已${fn}，看后续消息` : single ? "" : given.join("、"), delegation, automation),
        mark: "ok",
        footLeft: did("授权"),
        footRight: until ? `权限有效至 ${moment(until, now)}` : "长期有效",
        extra: answerer ? "revoke" : void 0
      });
    }
    case "rejected":
      return line({ title: "没有授权", sub: join(undone, "24 小时后可再申请"), mark: "no", dim: true, footLeft: did("答复") });
    case "expired":
      return line({ title: "申请无人答复，已过期", sub: join("没有新增权限", undone && `也${undone}`), mark: "late", dim: true, footRight: footRight || moment(card.expires_at, now) });
    case "revoked":
      return line({ title: "权限已收回", sub: `${glue(name, "不能再")}${place && `在${place}`}${fn || "使用这些功能"}`, mark: "no", dim: true, footLeft: did("收回") });
    default:
      return line({
        title: "申请已撤回",
        sub: join("没有新增权限", undone && `也${undone}`),
        mark: "no",
        dim: true,
        footLeft: by ? did("撤回") : card.requested_by ? glue(called(card.requested_by), "撤回") : asked
      });
  }
}

// src/element.ts
var SVG = "http://www.w3.org/2000/svg";
var ICONS = {
  check: "M5.500 12.500l4 4L18.500 8",
  no: "M7.500 7.500l9 9M16.500 7.500l-9 9",
  bad: "M12 6.500v7M12 17.300v.1",
  late: "M12 6.500V12l3.500 2",
  "message.redact": "M9 7l-4.500 4.500L9 16M5 11.500h9a4.500 4.500 0 0 1 0 9h-2",
  "member.kick": "M13 4.500H7a1.500 1.500 0 0 0-1.500 1.500v12A1.500 1.500 0 0 0 7 19.500h6M10.500 12H20M16.500 8.500L20 12l-3.500 3.500",
  "member.mute": "M5 9.500v5h3l4.500 4v-13L8 9.500zM16.500 9.500l4 5M20.500 9.500l-4 5",
  "member.invite": "M15 21v-2a4 4 0 0 0-4-4H5a4 4 0 0 0-4 4v2M8 11a4 4 0 1 0 0-8 4 4 0 0 0 0 8M19 8v6M16 11h6",
  "room.pins": "M9 4h6l-1 6 3 3.500H7L10 10zM12 13.500V20",
  "room.update": "M5 19h3.500L19 8.500 15.500 5 5 15.500zM13 7.500l3.500 3.500",
  other: "M13 3.500L6 13.500h5L10 20.500l8-11h-5.500z"
};
function icon(name, size) {
  const svg = document.createElementNS(SVG, "svg");
  for (const [k, v] of Object.entries({
    width: size,
    height: size,
    viewBox: "0 0 24 24",
    fill: "none",
    stroke: "currentColor",
    "stroke-width": 2.4,
    "stroke-linecap": "round",
    "stroke-linejoin": "round",
    "aria-hidden": "true"
  })) svg.setAttribute(k, String(v));
  const path = document.createElementNS(SVG, "path");
  path.setAttribute("d", ICONS[name] ?? ICONS.other);
  svg.append(path);
  return svg;
}
function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) if (v != null) node.setAttribute(k, v);
  node.append(...children.filter((c) => !!c));
  return node;
}
var sheet;
function applyStyle(root) {
  if ("adoptedStyleSheets" in root && typeof CSSStyleSheet.prototype.replaceSync === "function") {
    if (!sheet) {
      sheet = new CSSStyleSheet();
      sheet.replaceSync(STYLE);
    }
    root.adoptedStyleSheets = [sheet];
    return;
  }
  root.append(el("style", {}, STYLE));
}
var Base = globalThis.HTMLElement ?? class {
};
var KizunaCard = class extends Base {
  #card = null;
  #bot = "";
  #viewer = null;
  #resolveUser;
  #fallback = "";
  #values = {};
  #busy = false;
  #error = "";
  #body;
  #timer;
  #queued = false;
  get card() {
    return this.#card;
  }
  set card(card) {
    const next = card ?? null;
    const same = JSON.stringify({ ...this.#card, result: null }) === JSON.stringify({ ...next, result: null });
    if (!same) this.#values = supported(next) ? defaults(next) : {};
    if (!same || next?.result) {
      this.#busy = false;
      this.#error = "";
    }
    this.#card = next;
    this.#queue();
  }
  /** 机器人的联邦地址，即卡片消息的发送者。 */
  get bot() {
    return this.#bot;
  }
  set bot(v) {
    this.#bot = v ?? "";
    this.#queue();
  }
  get viewer() {
    return this.#viewer;
  }
  set viewer(v) {
    this.#viewer = v ?? null;
    this.#queue();
  }
  get resolveUser() {
    return this.#resolveUser;
  }
  set resolveUser(v) {
    this.#resolveUser = v;
    this.#queue();
  }
  /** 消息的 `fallback_text`；遇到不认识的卡片时显示。 */
  get fallback() {
    return this.#fallback;
  }
  set fallback(v) {
    this.#fallback = v ?? "";
    this.#queue();
  }
  connectedCallback() {
    if (!this.shadowRoot) {
      const root = this.attachShadow({ mode: "open" });
      applyStyle(root);
      this.#body = el("div", { tabindex: "-1" });
      this.#body.style.outline = "none";
      root.append(this.#body);
      for (const key of ["card", "bot", "viewer", "resolveUser", "fallback"]) {
        if (!Object.hasOwn(this, key)) continue;
        const value = this[key];
        delete this[key];
        this[key] = value;
      }
    }
    this.#render();
  }
  disconnectedCallback() {
    clearTimeout(this.#timer);
  }
  #queue() {
    if (this.#queued || !this.#body) return;
    this.#queued = true;
    queueMicrotask(() => {
      this.#queued = false;
      if (this.isConnected) this.#render();
    });
  }
  #render() {
    const body = this.#body;
    const card = this.#card;
    clearTimeout(this.#timer);
    const focused = this.shadowRoot.activeElement;
    const key = focused?.getAttribute("data-key");
    if (!supported(card)) {
      body.replaceChildren(this.#fallback ? el("p", { class: "fallback" }, this.#fallback) : "");
      return;
    }
    const now = Date.now();
    const v = cardView(card, this.#bot, this.#viewer, this.#resolveUser, now);
    const danger = v.layout === "open" && card.actions.some((a) => a.style === "danger");
    body.replaceChildren(
      el(
        "section",
        { class: `card ${v.layout}${v.dim ? " dim" : ""}${danger ? " danger" : ""}`, "aria-label": v.title },
        el("div", { class: "paper" }, ...v.layout === "open" ? this.#open(card, v) : this.#line(card, v)),
        el("div", { class: "foot" }, el("span", {}, v.footLeft), el("span", {}, v.footRight))
      )
    );
    if (focused) {
      const again = key ? body.querySelector(`[data-key="${CSS.escape(key)}"]:not(:disabled)`) : null;
      (again ?? body).focus({ preventScroll: true });
    }
    const next = [card.expires_at, card.continue?.until, card.result?.expires_at].map((at) => Date.parse(at ?? "")).filter((at) => at > now);
    if (next.length && Math.min(...next) - now < 2 ** 31) this.#timer = setTimeout(() => this.#render(), Math.min(...next) - now + 50);
  }
  #face(card) {
    const { user, url, alt } = card.image ?? {};
    const target = card.kind === "grant" ? this.#bot : user || this.#bot;
    const p = person(target, this.#resolveUser);
    const src = card.kind === "confirm" && url ? url : p.avatar;
    const letter = () => el("span", { class: "face", "aria-hidden": "true" }, [...p.name][0] ?? "?");
    if (!src) return letter();
    const img = el("img", { class: url ? "face square" : "face", src, alt: url ? alt ?? "" : "" });
    img.addEventListener("error", () => img.replaceWith(letter()), { once: true });
    return img;
  }
  #line(card, v) {
    const extra = v.extra;
    return [
      el(
        "div",
        { class: "head" },
        this.#face(card),
        el("div", { role: "status" }, el("p", { class: "tag" }, v.tag), el("h3", {}, v.title), v.sub && el("p", { class: "sub" }, v.sub)),
        v.mark && this.#mark(v.mark)
      ),
      extra && el("div", { class: "acts one" }, this.#button(extra === "withdraw" ? "撤回申请" : "收回权限", "go", extra, () => this.#send(`kizuna-${extra}`))),
      el("p", { class: "error", role: "alert" }, this.#error)
    ];
  }
  #mark(m) {
    return el("span", { class: `mark ${m}`, "aria-hidden": "true" }, m === "wait" ? "" : icon(m === "ok" ? "check" : m, 17));
  }
  #open(card, v) {
    const image = card.image;
    const cover = card.kind === "confirm" && image?.url ? el("img", { class: "cover", src: image.url, alt: image.alt ?? "" }) : null;
    cover?.addEventListener("error", () => cover.remove(), { once: true });
    const first = lead(card);
    const body = card.blocks.filter((b) => b !== first && !this.#implied(card, b));
    const text = el("div", {}, el("p", { class: "tag" }, v.tag), el("h3", {}, v.title), v.sub && el("p", { class: "sub" }, v.sub));
    const error = el("p", { class: "error", role: "alert" }, this.#error);
    const submit = (action) => {
      const why = action === "approve" ? invalid(card, this.#values) : "";
      if (why) {
        error.textContent = why;
        return;
      }
      const values = action === "approve" && Object.keys(this.#values).length ? { ...this.#values } : void 0;
      this.#send("kizuna-answer", values ? { action, values } : { action });
    };
    const buttons = ["reject", "approve"].flatMap((id) => {
      const a = card.actions.find((x) => x.id === id);
      return a ? [this.#button(a.text, id === "approve" ? "go yes" : "go", id, () => submit(id))] : [];
    });
    const rest = body.filter((b) => !(b.type === "text" && b.from));
    const delegates = card.kind === "grant" ? rest.filter((b) => this.#isSwitchGroup(b, "delegate.")) : [];
    const autos = card.kind === "grant" ? rest.filter((b) => this.#isSwitchGroup(b, "auto.")) : [];
    let renderedDelegates = false;
    let renderedAutos = false;
    const contentBlocks = [];
    for (const b of rest) {
      if (delegates.length > 0 && this.#isSwitchGroup(b, "delegate.")) {
        if (!renderedDelegates) {
          renderedDelegates = true;
          const host = this.#bot ? domainOf(this.#bot) : "";
          contentBlocks.push(
            this.#switchGroup(
              card,
              delegates,
              "delegate.",
              host ? `另允许 ${host} 站长在非群管时指挥` : "另允许来源站站长在非群管时指挥",
              "仅限已勾选功能，执行前仍须本人确认"
            )
          );
        }
        continue;
      }
      if (autos.length > 0 && this.#isSwitchGroup(b, "auto.")) {
        if (!renderedAutos) {
          renderedAutos = true;
          contentBlocks.push(
            this.#switchGroup(
              card,
              autos,
              "auto.",
              "另允许按自动守护规则免确认执行",
              "仅限已勾选功能，且仅响应真实禁言/踢出事件并受频控保护"
            )
          );
        }
        continue;
      }
      contentBlocks.push(this.#block(card, b));
    }
    return [
      cover,
      text,
      ...body.filter((b) => b.type === "text" && b.from).map((b) => this.#block(card, b)),
      v.note && el("p", { class: "note" }, v.note),
      ...contentBlocks,
      error,
      el("div", { class: "acts" }, ...buttons),
      v.extra === "withdraw" && el("div", { class: "acts one" }, this.#button("撤回申请", "go", "withdraw", () => this.#send("kizuna-withdraw")))
    ];
  }
  #isSwitchGroup(b, prefix) {
    return b.type === "switch" && !!b.id?.startsWith(prefix);
  }
  #switchFnName(card, b, prefix) {
    const fnId = (b.id ?? "").slice(prefix.length);
    const option = card.blocks.find((x) => x.type === "checks" && x.id === "functions")?.options?.find((o) => o.id === fnId);
    if (option?.text) return option.text;
    const quoted = b.label?.match(/「([^」]+)」/);
    if (quoted?.[1]) return quoted[1];
    return b.label || fnId;
  }
  #switchGroup(card, blocks, prefix, title, caption) {
    const picked = () => Array.isArray(this.#values.functions) ? this.#values.functions : null;
    const rows = blocks.map((b) => {
      const id = b.id ?? "";
      const fnId = id.slice(prefix.length);
      const label = this.#switchFnName(card, b, prefix);
      const selected = picked();
      const off = selected != null && !selected.includes(fnId);
      const node = el(
        "button",
        {
          type: "button",
          class: off ? "switch off" : "switch",
          role: "switch",
          "aria-checked": String(!!this.#values[id]),
          "aria-label": b.label || label,
          "data-key": id,
          "data-delegate-for": fnId
        },
        el("span", {}, label),
        el("i")
      );
      node.disabled = this.#busy;
      node.addEventListener("click", () => {
        this.#values[id] = !this.#values[id];
        node.setAttribute("aria-checked", String(!!this.#values[id]));
      });
      return node;
    });
    return el(
      "div",
      { class: "delegates", role: "group", "aria-label": title },
      el("p", { class: "delegates-head" }, title, el("small", {}, caption)),
      el("div", { class: "delegates-list" }, ...rows)
    );
  }
  #syncDelegates() {
    const picked = Array.isArray(this.#values.functions) ? this.#values.functions : null;
    if (!picked || !this.#body) return;
    for (const row of this.#body.querySelectorAll("[data-delegate-for]")) {
      const fnId = row.getAttribute("data-delegate-for") ?? "";
      row.classList.toggle("off", !picked.includes(fnId));
    }
  }
  /** 只申请一项功能时标题已经写明，不再让人勾选；提交时仍带上它。 */
  #implied(card, b) {
    return card.kind === "grant" && b.type === "checks" && b.id === "functions" && b.options?.length === 1;
  }
  #button(text, cls, key, on) {
    const b = el("button", { type: "button", class: cls, "data-key": key }, text);
    b.disabled = this.#busy;
    b.addEventListener("click", on);
    return b;
  }
  #block(card, b) {
    const id = b.id ?? "";
    const set = (v) => {
      this.#values[id] = v;
    };
    const lock = (node) => {
      node.disabled = this.#busy;
      return node;
    };
    switch (b.type) {
      case "text":
        if (card.kind === "confirm" && !b.from) return el("p", { class: "note" }, b.text ?? "");
        return el("p", { class: "say" }, b.from && el("small", {}, `${person(b.from, this.#resolveUser).name} 说`), b.text ?? "");
      case "fields":
        return el("dl", {}, ...(b.items ?? []).flatMap(({ label, value: raw, at }) => {
          const value = at ? moment(at, Date.now()) : raw;
          const long = [...value].length > 60 || value.includes("\n");
          return [el("dt", { class: long ? "long" : null }, label), el("dd", long ? { class: "long", tabindex: "0", role: "group", "aria-label": label } : {}, value)];
        }));
      case "checks":
        return el("div", { class: "group", role: "group", "aria-label": b.label }, ...(b.options ?? []).map((o) => {
          const on = () => this.#values[id]?.includes(o.id) ?? false;
          const node = lock(el(
            "button",
            { type: "button", class: "check", role: "checkbox", "aria-checked": String(on()), "data-key": `${id}:${o.id}` },
            el("i", {}, icon(o.id, 18)),
            el("b", {}, o.text, o.hint && el("small", {}, o.hint)),
            el("span", { class: "box" }, icon("check", 15))
          ));
          node.addEventListener("click", () => {
            const now = this.#values[id] ?? [];
            set((b.options ?? []).map((x) => x.id).filter((x) => x === o.id ? !on() : now.includes(x)));
            node.setAttribute("aria-checked", String(on()));
            if (id === "functions") this.#syncDelegates();
          });
          return node;
        }));
      case "choice": {
        const options = b.options ?? [];
        const nodes = options.map((o, i) => {
          const node = lock(el("button", { type: "button", role: "radio", "data-key": `${id}:${o.id}` }, o.text));
          node.addEventListener("click", () => pick(i));
          node.addEventListener("keydown", (e) => {
            const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
            if (!step) return;
            e.preventDefault();
            pick((i + step + options.length) % options.length);
          });
          return node;
        });
        const mark = () => {
          const at = options.findIndex((o) => o.id === this.#values[id]);
          nodes.forEach((n, i) => {
            n.setAttribute("aria-checked", String(i === at));
            n.tabIndex = i === Math.max(at, 0) ? 0 : -1;
          });
        };
        const pick = (i) => {
          set(options[i].id);
          mark();
          nodes[i].focus();
        };
        mark();
        return el("div", { class: "pick" }, el("span", { "aria-hidden": "true" }, b.label), el("div", { role: "radiogroup", "aria-label": b.label }, ...nodes));
      }
      case "switch": {
        const node = lock(el("button", { type: "button", class: "switch", role: "switch", "aria-checked": String(!!this.#values[id]), "data-key": id }, el("span", {}, b.label), el("i")));
        node.addEventListener("click", () => {
          set(!this.#values[id]);
          node.setAttribute("aria-checked", String(!!this.#values[id]));
        });
        return node;
      }
      case "number": {
        const node = lock(el("input", { type: "number", step: "any", min: b.min?.toString(), max: b.max?.toString(), "data-key": id }));
        node.value = String(this.#values[id] ?? "");
        node.addEventListener("input", () => set(node.valueAsNumber));
        return el("label", { class: "field" }, b.label, el("span", {}, node, b.unit));
      }
      case "input": {
        const long = (b.max_length ?? 0) > 120;
        const node = lock(long ? el("textarea", { "data-key": id }) : el("input", { type: "text", "data-key": id }));
        node.value = String(this.#values[id] ?? "");
        node.addEventListener("input", () => set(node.value));
        return el("label", { class: "field" }, b.label, el("span", {}, node));
      }
    }
  }
  #send(type, answer = {}) {
    if (this.#busy) return;
    const waiting = [];
    const card = this.#card;
    const detail = { ...answer, waitUntil: (p) => void waiting.push(p) };
    this.#error = "";
    if (!this.dispatchEvent(new CustomEvent(type, { detail, bubbles: true, composed: true, cancelable: true }))) return;
    this.#busy = true;
    this.#render();
    Promise.all(waiting).catch((err) => {
      if (this.#card !== card && this.#card?.result) return;
      this.#busy = false;
      this.#error = err instanceof Error && err.message ? err.message : "没有成功，请再试一次";
      this.#queue();
    });
  }
  /** 查看者此刻能否答复。 */
  get answerable() {
    return supported(this.#card) && canAnswer(this.#card, this.#viewer) && cardView(this.#card, this.#bot, this.#viewer, this.#resolveUser, Date.now()).layout === "open";
  }
};

// src/index.ts
if (typeof customElements !== "undefined" && !customElements.get("kizuna-card")) customElements.define("kizuna-card", KizunaCard);
export {
  CARD_VERSION,
  KizunaCard
};
