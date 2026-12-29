// 外层一圈网站的颜色，内层白纸。颜色都从 --kizuna-accent 推算，网站只需要设置这一个变量。
// 亮度固定，只取它的色相与饱和度：主色很深或接近黑白的网站，文字也看得清。
export const STYLE = /* css */ `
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
`;
