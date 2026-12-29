import { STYLE } from './style.js';
import type { CardAnswer, CardBlock, CardState, CardValue, CardViewer, ResolveUser } from './types.js';
import { canAnswer, cardView, defaults, domainOf, invalid, lead, moment, person, supported, type CardView, type Mark } from './view.js';

/** 三个事件共用的附加能力：把请求的 Promise 交给组件，失败时按钮恢复并显示原因。 */
export interface CardEventDetail {
  waitUntil(promise: Promise<unknown>): void;
}

export interface CardAnswerDetail extends CardEventDetail, CardAnswer {}

export interface KizunaCardEventMap {
  /** 答复者点了按钮。 */
  'kizuna-answer': CustomEvent<CardAnswerDetail>;
  /** 发起人撤回申请。 */
  'kizuna-withdraw': CustomEvent<CardEventDetail>;
  /** 答复者收回已经同意的权限。 */
  'kizuna-revoke': CustomEvent<CardEventDetail>;
}

const SVG = 'http://www.w3.org/2000/svg';
const ICONS: Record<string, string> = {
  check: 'M5.500 12.500l4 4L18.500 8',
  no: 'M7.500 7.500l9 9M16.500 7.500l-9 9',
  bad: 'M12 6.500v7M12 17.300v.1',
  late: 'M12 6.500V12l3.500 2',
  'message.redact': 'M9 7l-4.500 4.500L9 16M5 11.500h9a4.500 4.500 0 0 1 0 9h-2',
  'member.kick': 'M13 4.500H7a1.500 1.500 0 0 0-1.500 1.500v12A1.500 1.500 0 0 0 7 19.500h6M10.500 12H20M16.500 8.500L20 12l-3.500 3.500',
  'member.mute': 'M5 9.500v5h3l4.500 4v-13L8 9.500zM16.500 9.500l4 5M20.500 9.500l-4 5',
  'member.invite': 'M15 21v-2a4 4 0 0 0-4-4H5a4 4 0 0 0-4 4v2M8 11a4 4 0 1 0 0-8 4 4 0 0 0 0 8M19 8v6M16 11h6',
  'room.pins': 'M9 4h6l-1 6 3 3.500H7L10 10zM12 13.500V20',
  'room.update': 'M5 19h3.500L19 8.500 15.500 5 5 15.500zM13 7.500l3.500 3.500',
  other: 'M13 3.500L6 13.500h5L10 20.500l8-11h-5.500z',
};

function icon(name: string, size: number): SVGSVGElement {
  const svg = document.createElementNS(SVG, 'svg');
  for (const [k, v] of Object.entries({
    width: size, height: size, viewBox: '0 0 24 24', fill: 'none', stroke: 'currentColor',
    'stroke-width': 2.4, 'stroke-linecap': 'round', 'stroke-linejoin': 'round', 'aria-hidden': 'true',
  })) svg.setAttribute(k, String(v));
  const path = document.createElementNS(SVG, 'path');
  path.setAttribute('d', ICONS[name] ?? ICONS.other);
  svg.append(path);
  return svg;
}

type Child = Node | string | null | undefined | false;

// 卡片内容来自其他网站，只用 textContent 与属性写入，不拼接 HTML。
function el<K extends keyof HTMLElementTagNameMap>(tag: K, attrs: Record<string, string | null | undefined> = {}, ...children: Child[]): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) if (v != null) node.setAttribute(k, v);
  node.append(...children.filter((c): c is Node | string => !!c));
  return node;
}

let sheet: CSSStyleSheet | undefined;

/** 严格的 CSP 会拦截行内 <style>，因此优先用可构造样式表。 */
function applyStyle(root: ShadowRoot): void {
  if ('adoptedStyleSheets' in root && typeof CSSStyleSheet.prototype.replaceSync === 'function') {
    if (!sheet) {
      sheet = new CSSStyleSheet();
      sheet.replaceSync(STYLE);
    }
    root.adoptedStyleSheets = [sheet];
    return;
  }
  root.append(el('style', {}, STYLE));
}

// 服务端渲染时没有 HTMLElement；此时只导出类，不注册。
const Base = (globalThis.HTMLElement ?? class {}) as typeof HTMLElement;

/**
 * 显示一张 Kizuna 卡片。数据用属性（property）传入，任何一项变化都会重新显示：
 * `card` 是消息内容，`bot` 是消息发送者的联邦地址，`viewer` 是当前登录的人，`resolveUser` 提供名字与头像。
 */
export class KizunaCard extends Base {
  #card: CardState | null = null;
  #bot = '';
  #viewer: CardViewer | null = null;
  #resolveUser: ResolveUser | undefined;
  #fallback = '';
  #values: Record<string, CardValue> = {};
  #busy = false;
  #error = '';
  #body: HTMLElement | undefined;
  #timer: ReturnType<typeof setTimeout> | undefined;
  #queued = false;

  get card(): CardState | null {
    return this.#card;
  }
  set card(card: CardState | null | undefined) {
    const next = card ?? null;
    // 重复传入同一张未答复的卡片时，保留正在填写的内容。
    const same = JSON.stringify({ ...this.#card, result: null }) === JSON.stringify({ ...next, result: null });
    if (!same) this.#values = supported(next) ? defaults(next) : {};
    if (!same || next?.result) {
      this.#busy = false;
      this.#error = '';
    }
    this.#card = next;
    this.#queue();
  }

  /** 机器人的联邦地址，即卡片消息的发送者。 */
  get bot(): string {
    return this.#bot;
  }
  set bot(v: string | null | undefined) {
    this.#bot = v ?? '';
    this.#queue();
  }

  get viewer(): CardViewer | null {
    return this.#viewer;
  }
  set viewer(v: CardViewer | null | undefined) {
    this.#viewer = v ?? null;
    this.#queue();
  }

  get resolveUser(): ResolveUser | undefined {
    return this.#resolveUser;
  }
  set resolveUser(v: ResolveUser | undefined) {
    this.#resolveUser = v;
    this.#queue();
  }

  /** 消息的 `fallback_text`；遇到不认识的卡片时显示。 */
  get fallback(): string {
    return this.#fallback;
  }
  set fallback(v: string | null | undefined) {
    this.#fallback = v ?? '';
    this.#queue();
  }

  connectedCallback(): void {
    if (!this.shadowRoot) {
      const root = this.attachShadow({ mode: 'open' });
      applyStyle(root);
      this.#body = el('div', { tabindex: '-1' });
      this.#body.style.outline = 'none';
      root.append(this.#body);
      // 框架可能在注册之前就设置了属性，它们此时还是普通字段，会挡住存取器。
      for (const key of ['card', 'bot', 'viewer', 'resolveUser', 'fallback'] as const) {
        if (!Object.hasOwn(this, key)) continue;
        const value = this[key];
        delete (this as Record<string, unknown>)[key];
        (this as Record<string, unknown>)[key] = value;
      }
    }
    this.#render();
  }

  disconnectedCallback(): void {
    clearTimeout(this.#timer);
  }

  #queue(): void {
    if (this.#queued || !this.#body) return;
    this.#queued = true;
    queueMicrotask(() => {
      this.#queued = false;
      if (this.isConnected) this.#render();
    });
  }

  #render(): void {
    const body = this.#body!;
    const card = this.#card;
    clearTimeout(this.#timer);
    const focused = this.shadowRoot!.activeElement;
    const key = focused?.getAttribute('data-key');
    if (!supported(card)) {
      body.replaceChildren(this.#fallback ? el('p', { class: 'fallback' }, this.#fallback) : '');
      return;
    }
    const now = Date.now();
    const v = cardView(card, this.#bot, this.#viewer, this.#resolveUser, now);
    const danger = v.layout === 'open' && card.actions.some((a) => a.style === 'danger');
    body.replaceChildren(
      el('section', { class: `card ${v.layout}${v.dim ? ' dim' : ''}${danger ? ' danger' : ''}`, 'aria-label': v.title },
        el('div', { class: 'paper' }, ...(v.layout === 'open' ? this.#open(card, v) : this.#line(card, v))),
        el('div', { class: 'foot' }, el('span', {}, v.footLeft), el('span', {}, v.footRight))),
    );
    // 重画后把焦点放回同一个控件；控件已经消失时留在卡片上，键盘用户不会被甩到页面开头。
    if (focused) {
      const again = key ? body.querySelector<HTMLElement>(`[data-key="${CSS.escape(key)}"]:not(:disabled)`) : null;
      (again ?? body).focus({ preventScroll: true });
    }
    const next = [card.expires_at, card.continue?.until, card.result?.expires_at].map((at) => Date.parse(at ?? '')).filter((at) => at > now);
    // setTimeout 超过约 24.8 天会立即触发，更久的到期等下次显示时再算。
    if (next.length && Math.min(...next) - now < 2 ** 31) this.#timer = setTimeout(() => this.#render(), Math.min(...next) - now + 50);
  }

  #face(card: CardState): Child {
    const { user, url, alt } = card.image ?? {};
    const target = card.kind === 'grant' ? this.#bot : user || this.#bot;
    const p = person(target, this.#resolveUser);
    const src = card.kind === 'confirm' && url ? url : p.avatar;
    const letter = () => el('span', { class: 'face', 'aria-hidden': 'true' }, [...p.name][0] ?? '?');
    if (!src) return letter();
    const img = el('img', { class: url ? 'face square' : 'face', src, alt: url ? (alt ?? '') : '' });
    img.addEventListener('error', () => img.replaceWith(letter()), { once: true });
    return img;
  }

  #line(card: CardState, v: CardView): Child[] {
    const extra = v.extra;
    return [
      el('div', { class: 'head' }, this.#face(card),
        el('div', { role: 'status' }, el('p', { class: 'tag' }, v.tag), el('h3', {}, v.title), v.sub && el('p', { class: 'sub' }, v.sub)),
        v.mark && this.#mark(v.mark)),
      extra && el('div', { class: 'acts one' }, this.#button(extra === 'withdraw' ? '撤回申请' : '收回权限', 'go', extra, () => this.#send(`kizuna-${extra}`))),
      el('p', { class: 'error', role: 'alert' }, this.#error),
    ];
  }

  #mark(m: Mark): Child {
    return el('span', { class: `mark ${m}`, 'aria-hidden': 'true' }, m === 'wait' ? '' : icon(m === 'ok' ? 'check' : m, 17));
  }

  #open(card: CardState, v: CardView): Child[] {
    const image = card.image;
    const cover = card.kind === 'confirm' && image?.url ? el('img', { class: 'cover', src: image.url, alt: image.alt ?? '' }) : null;
    cover?.addEventListener('error', () => cover.remove(), { once: true });
    const first = lead(card);
    const body = card.blocks.filter((b) => b !== first && !this.#implied(card, b));
    const text = el('div', {}, el('p', { class: 'tag' }, v.tag), el('h3', {}, v.title), v.sub && el('p', { class: 'sub' }, v.sub));
    const error = el('p', { class: 'error', role: 'alert' }, this.#error);
    const submit = (action: 'approve' | 'reject') => {
      const why = action === 'approve' ? invalid(card, this.#values) : '';
      if (why) {
        error.textContent = why;
        return;
      }
      const values = action === 'approve' && Object.keys(this.#values).length ? { ...this.#values } : undefined;
      this.#send('kizuna-answer', values ? { action, values } : { action });
    };
    // 同意放在右边；顺序固定，不随对方给出的顺序变化。
    const buttons = (['reject', 'approve'] as const).flatMap((id) => {
      const a = card.actions.find((x) => x.id === id);
      return a ? [this.#button(a.text, id === 'approve' ? 'go yes' : 'go', id, () => submit(id))] : [];
    });
    const rest = body.filter((b) => !(b.type === 'text' && b.from));
    const delegates = card.kind === 'grant' ? rest.filter((b) => this.#isSwitchGroup(b, 'delegate.')) : [];
    const autos = card.kind === 'grant' ? rest.filter((b) => this.#isSwitchGroup(b, 'auto.')) : [];
    let renderedDelegates = false;
    let renderedAutos = false;
    const contentBlocks: Child[] = [];
    for (const b of rest) {
      if (delegates.length > 0 && this.#isSwitchGroup(b, 'delegate.')) {
        if (!renderedDelegates) {
          renderedDelegates = true;
          const host = this.#bot ? domainOf(this.#bot) : '';
          contentBlocks.push(
            this.#switchGroup(
              card,
              delegates,
              'delegate.',
              host ? `另允许 ${host} 站长在非群管时指挥` : '另允许来源站站长在非群管时指挥',
              '仅限已勾选功能，执行前仍须本人确认',
            ),
          );
        }
        continue;
      }
      if (autos.length > 0 && this.#isSwitchGroup(b, 'auto.')) {
        if (!renderedAutos) {
          renderedAutos = true;
          contentBlocks.push(
            this.#switchGroup(
              card,
              autos,
              'auto.',
              '另允许按自动守护规则免确认执行',
              '仅限已勾选功能，且仅响应真实禁言/踢出事件并受频控保护',
            ),
          );
        }
        continue;
      }
      contentBlocks.push(this.#block(card, b));
    }
    return [
      cover,
      text,
      ...body.filter((b) => b.type === 'text' && b.from).map((b) => this.#block(card, b)),
      v.note && el('p', { class: 'note' }, v.note),
      ...contentBlocks,
      error,
      el('div', { class: 'acts' }, ...buttons),
      v.extra === 'withdraw' && el('div', { class: 'acts one' }, this.#button('撤回申请', 'go', 'withdraw', () => this.#send('kizuna-withdraw'))),
    ];
  }

  #isSwitchGroup(b: CardBlock, prefix: string): boolean {
    return b.type === 'switch' && !!b.id?.startsWith(prefix);
  }

  #switchFnName(card: CardState, b: CardBlock, prefix: string): string {
    const fnId = (b.id ?? '').slice(prefix.length);
    const option = card.blocks
      .find((x) => x.type === 'checks' && x.id === 'functions')
      ?.options?.find((o) => o.id === fnId);
    if (option?.text) return option.text;
    const quoted = b.label?.match(/「([^」]+)」/);
    if (quoted?.[1]) return quoted[1];
    return b.label || fnId;
  }

  #switchGroup(card: CardState, blocks: CardBlock[], prefix: string, title: string, caption: string): HTMLElement {
    const picked = () => (Array.isArray(this.#values.functions) ? (this.#values.functions as string[]) : null);
    const rows = blocks.map((b) => {
      const id = b.id ?? '';
      const fnId = id.slice(prefix.length);
      const label = this.#switchFnName(card, b, prefix);
      const selected = picked();
      const off = selected != null && !selected.includes(fnId);
      const node = el(
        'button',
        {
          type: 'button',
          class: off ? 'switch off' : 'switch',
          role: 'switch',
          'aria-checked': String(!!this.#values[id]),
          'aria-label': b.label || label,
          'data-key': id,
          'data-delegate-for': fnId,
        },
        el('span', {}, label),
        el('i'),
      );
      node.disabled = this.#busy;
      node.addEventListener('click', () => {
        this.#values[id] = !this.#values[id];
        node.setAttribute('aria-checked', String(!!this.#values[id]));
      });
      return node;
    });
    return el(
      'div',
      { class: 'delegates', role: 'group', 'aria-label': title },
      el('p', { class: 'delegates-head' }, title, el('small', {}, caption)),
      el('div', { class: 'delegates-list' }, ...rows),
    );
  }

  #syncDelegates(): void {
    const picked = Array.isArray(this.#values.functions) ? (this.#values.functions as string[]) : null;
    if (!picked || !this.#body) return;
    for (const row of this.#body.querySelectorAll<HTMLElement>('[data-delegate-for]')) {
      const fnId = row.getAttribute('data-delegate-for') ?? '';
      row.classList.toggle('off', !picked.includes(fnId));
    }
  }

  /** 只申请一项功能时标题已经写明，不再让人勾选；提交时仍带上它。 */
  #implied(card: CardState, b: CardBlock): boolean {
    return card.kind === 'grant' && b.type === 'checks' && b.id === 'functions' && b.options?.length === 1;
  }

  #button(text: string, cls: string, key: string, on: () => void): HTMLButtonElement {
    const b = el('button', { type: 'button', class: cls, 'data-key': key }, text);
    b.disabled = this.#busy;
    b.addEventListener('click', on);
    return b;
  }

  #block(card: CardState, b: CardBlock): Child {
    const id = b.id ?? '';
    const set = (v: CardValue) => {
      this.#values[id] = v;
    };
    const lock = <T extends HTMLButtonElement | HTMLInputElement | HTMLTextAreaElement>(node: T): T => {
      node.disabled = this.#busy;
      return node;
    };
    switch (b.type) {
      case 'text':
        if (card.kind === 'confirm' && !b.from) return el('p', { class: 'note' }, b.text ?? '');
        return el('p', { class: 'say' }, b.from && el('small', {}, `${person(b.from, this.#resolveUser).name} 说`), b.text ?? '');
      case 'fields':
        return el('dl', {}, ...(b.items ?? []).flatMap(({ label, value: raw, at }) => {
          const value = at ? moment(at, Date.now()) : raw;
          const long = [...value].length > 60 || value.includes('\n');
          return [el('dt', { class: long ? 'long' : null }, label), el('dd', long ? { class: 'long', tabindex: '0', role: 'group', 'aria-label': label } : {}, value)];
        }));
      case 'checks':
        return el('div', { class: 'group', role: 'group', 'aria-label': b.label }, ...(b.options ?? []).map((o) => {
          const on = () => (this.#values[id] as string[] | undefined)?.includes(o.id) ?? false;
          const node = lock(el('button', { type: 'button', class: 'check', role: 'checkbox', 'aria-checked': String(on()), 'data-key': `${id}:${o.id}` },
            el('i', {}, icon(o.id, 18)), el('b', {}, o.text, o.hint && el('small', {}, o.hint)), el('span', { class: 'box' }, icon('check', 15))));
          node.addEventListener('click', () => {
            const now = (this.#values[id] as string[] | undefined) ?? [];
            // 按选项的顺序保存，答复内容不受点击先后影响。
            set((b.options ?? []).map((x) => x.id).filter((x) => (x === o.id ? !on() : now.includes(x))));
            node.setAttribute('aria-checked', String(on()));
            if (id === 'functions') this.#syncDelegates();
          });
          return node;
        }));
      case 'choice': {
        const options = b.options ?? [];
        const nodes = options.map((o, i) => {
          const node = lock(el('button', { type: 'button', role: 'radio', 'data-key': `${id}:${o.id}` }, o.text));
          node.addEventListener('click', () => pick(i));
          node.addEventListener('keydown', (e) => {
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
            n.setAttribute('aria-checked', String(i === at));
            n.tabIndex = i === Math.max(at, 0) ? 0 : -1;
          });
        };
        const pick = (i: number) => {
          set(options[i].id);
          mark();
          nodes[i].focus();
        };
        mark();
        return el('div', { class: 'pick' }, el('span', { 'aria-hidden': 'true' }, b.label), el('div', { role: 'radiogroup', 'aria-label': b.label }, ...nodes));
      }
      case 'switch': {
        const node = lock(el('button', { type: 'button', class: 'switch', role: 'switch', 'aria-checked': String(!!this.#values[id]), 'data-key': id }, el('span', {}, b.label), el('i')));
        node.addEventListener('click', () => {
          set(!this.#values[id]);
          node.setAttribute('aria-checked', String(!!this.#values[id]));
        });
        return node;
      }
      case 'number': {
        const node = lock(el('input', { type: 'number', step: 'any', min: b.min?.toString(), max: b.max?.toString(), 'data-key': id }));
        node.value = String(this.#values[id] ?? '');
        node.addEventListener('input', () => set(node.valueAsNumber));
        return el('label', { class: 'field' }, b.label, el('span', {}, node, b.unit));
      }
      case 'input': {
        const long = (b.max_length ?? 0) > 120;
        const node = lock(long ? el('textarea', { 'data-key': id }) : el('input', { type: 'text', 'data-key': id }));
        node.value = String(this.#values[id] ?? '');
        node.addEventListener('input', () => set(node.value));
        return el('label', { class: 'field' }, b.label, el('span', {}, node));
      }
    }
  }

  #send(type: keyof KizunaCardEventMap, answer: Partial<CardAnswer> = {}): void {
    if (this.#busy) return;
    const waiting: Promise<unknown>[] = [];
    const card = this.#card;
    const detail = { ...answer, waitUntil: (p: Promise<unknown>) => void waiting.push(p) };
    this.#error = '';
    if (!this.dispatchEvent(new CustomEvent(type, { detail, bubbles: true, composed: true, cancelable: true }))) return;
    this.#busy = true;
    this.#render();
    // 请求成功后保持禁用，等带结果的卡片到达；失败才恢复。
    Promise.all(waiting).catch((err: unknown) => {
      if (this.#card !== card && this.#card?.result) return;
      this.#busy = false;
      this.#error = err instanceof Error && err.message ? err.message : '没有成功，请再试一次';
      this.#queue();
    });
  }

  /** 查看者此刻能否答复。 */
  get answerable(): boolean {
    return supported(this.#card) && canAnswer(this.#card, this.#viewer) && cardView(this.#card, this.#bot, this.#viewer, this.#resolveUser, Date.now()).layout === 'open';
  }
}

export interface KizunaCard {
  addEventListener<K extends keyof KizunaCardEventMap>(type: K, listener: (this: KizunaCard, ev: KizunaCardEventMap[K]) => void, options?: boolean | AddEventListenerOptions): void;
  addEventListener(type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | AddEventListenerOptions): void;
}

declare global {
  interface HTMLElementTagNameMap {
    'kizuna-card': KizunaCard;
  }
}
