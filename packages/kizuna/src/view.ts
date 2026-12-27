import {
  CARD_VERSION,
  type CardBlock,
  type CardPerson,
  type CardState,
  type CardStatus,
  type CardValue,
  type CardViewer,
  type ResolveUser,
} from './types.js';

export type Mark = 'ok' | 'no' | 'bad' | 'late' | 'wait';

/** 一张卡片此刻该显示什么；不含任何 DOM，便于测试。 */
export interface CardView {
  /** `open` 显示全部内容与按钮，`line` 收成一行。 */
  layout: 'open' | 'line';
  title: string;
  sub: string;
  mark?: Mark;
  /** 已经结束且没有新的结果，图片变灰。 */
  dim?: boolean;
  /** 一行右侧或卡片底部的操作。 */
  extra?: 'withdraw' | 'revoke';
  footLeft: string;
  footRight: string;
}

const FILLABLE = new Set(['checks', 'choice', 'switch', 'number', 'input']);
const KNOWN = new Set([...FILLABLE, 'text', 'fields']);

export const fillable = (b: CardBlock): boolean => FILLABLE.has(b.type);

/** 判断本包能否完整显示这张卡片；不能时只显示回退文本，绝不显示按钮。 */
export function supported(card: CardState | null | undefined): card is CardState {
  return (
    !!card &&
    card.version === CARD_VERSION &&
    (card.kind === 'grant' || card.kind === 'confirm') &&
    Array.isArray(card.blocks) &&
    card.blocks.every((b) => KNOWN.has(b.type) && (!fillable(b) || !!b.id)) &&
    Array.isArray(card.actions) &&
    card.actions.every((a) => a.id === 'approve' || a.id === 'reject') &&
    !!card.answerers
  );
}

export const domainOf = (address: string): string => address.slice(address.lastIndexOf('@') + 1);
const localOf = (address: string): string => address.slice(0, Math.max(address.lastIndexOf('@'), 0)) || address;

export function person(address: string, resolve?: ResolveUser): CardPerson & { site: string } {
  const p = resolve?.(address);
  return { name: p?.name || localOf(address), avatar: p?.avatar, site: p?.site || domainOf(address) };
}

/** 中文名字与后面的字相连，其他文字空一格。 */
const glue = (name: string, rest: string): string => (/[\w.)]$/.test(name) ? `${name} ${rest}` : `${name}${rest}`);

export function canAnswer(card: CardState, viewer?: CardViewer | null): boolean {
  if (!viewer) return false;
  if (viewer.canAnswer || card.answerers.users?.includes(viewer.user)) return true;
  return !!viewer.siteAdmin && !!card.answerers.site_admin && domainOf(viewer.user) === card.answerers.site_admin;
}

/** 发起人，或机器人所在网站的管理员，可以撤回还没答复的申请。 */
function canWithdraw(card: CardState, bot: string, viewer?: CardViewer | null): boolean {
  if (!viewer || card.kind !== 'grant') return false;
  return viewer.user === card.requested_by || (!!viewer.siteAdmin && domainOf(viewer.user) === domainOf(bot));
}

export function defaults(card: CardState): Record<string, CardValue> {
  const out: Record<string, CardValue> = {};
  for (const b of card.blocks) if (fillable(b) && b.id && b.value !== undefined) out[b.id] = b.value;
  return out;
}

/** 返回第一处不能提交的原因；可以提交时返回空字符串。 */
export function invalid(card: CardState, values: Record<string, CardValue>): string {
  for (const b of card.blocks) {
    if (!fillable(b) || !b.id) continue;
    const v = values[b.id];
    if (b.type === 'checks' && !(Array.isArray(v) && v.length)) return '至少选一项';
    if (b.type === 'number') {
      if (typeof v !== 'number' || !Number.isFinite(v)) return `“${b.label}”要填数字`;
      if (b.min != null && v < b.min) return `“${b.label}”不能小于 ${b.min}`;
      if (b.max != null && v > b.max) return `“${b.label}”不能大于 ${b.max}`;
    }
    if (b.type === 'input' && b.max_length && [...String(v ?? '')].length > b.max_length) return `“${b.label}”最多 ${b.max_length} 字`;
  }
  return '';
}

export const day = (at: string): string => {
  const d = new Date(at);
  return `${d.getMonth() + 1} 月 ${d.getDate()} 日`;
};

export function deadline(at: string, now: number): string {
  const d = new Date(at);
  if (d.toDateString() !== new Date(now).toDateString()) return `${day(at)}前有效`;
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')} 前有效`;
}

/** 列出申请的功能；`picked` 限定为实际同意的几项。 */
function functionNames(card: CardState, picked?: CardValue): string[] {
  const options = card.blocks.find((b) => b.type === 'checks' && b.id === 'functions')?.options ?? [];
  return options.filter((o) => !Array.isArray(picked) || picked.includes(o.id)).map((o) => o.text);
}

export function cardView(card: CardState, bot: string, viewer: CardViewer | null | undefined, resolve: ResolveUser | undefined, now: number): CardView {
  const name = person(bot, resolve).name;
  const mine = !!viewer && viewer.user === card.requested_by;
  const answerer = canAnswer(card, viewer);
  const footLeft = mine ? '你发起的' : card.requested_by ? glue(person(card.requested_by, resolve).name, '发起的') : `来自 ${person(bot, resolve).site}`;
  const result = card.result;
  let status: CardStatus = result?.status ?? 'pending';
  // 到期由各站自己判断：持有方的过期通知可能稍后才到，授权到期则不另行通知。
  if (status === 'pending' && now >= Date.parse(card.expires_at)) status = 'expired';
  const lapsed = status === 'approved' && !!result?.expires_at && now >= Date.parse(result.expires_at);
  const byMe = !!viewer && result?.answered_by === viewer.user;
  const line = (v: Partial<CardView> & { title: string }): CardView => ({ layout: 'line', sub: '', footLeft, footRight: '', ...v });

  if (card.kind === 'confirm') {
    const asker = person(card.requested_by ?? '', resolve).name;
    const detail = card.blocks.find((b) => b.type === 'fields')?.items?.[0];
    const sub = detail ? `${detail.label}：${detail.value}` : '';
    switch (status) {
      case 'pending':
        return answerer
          ? { layout: 'open', title: card.title, sub: '', footLeft, footRight: deadline(card.expires_at, now) }
          : line({ title: card.title, sub, footRight: glue(`等${asker}`, '答复') });
      case 'answering':
        return line({ title: '正在处理', sub: card.title, mark: 'wait' });
      case 'done':
        return line({ title: result?.note || '做好了', sub: result?.note ? '' : card.title, mark: 'ok' });
      case 'failed':
        return line({ title: '没有做成', sub: result?.note || card.title, mark: 'bad' });
      case 'rejected':
        return line({ title: byMe ? '你说算了' : '没有做', sub: card.title, mark: 'no', dim: true });
      case 'expired':
        return line({ title: '过期了，没有做', sub: card.title, mark: 'late', dim: true });
      default:
        return line({ title: '不用做了', sub: card.title, mark: 'no', dim: true });
    }
  }

  const all = functionNames(card);
  const list = all.join('、');
  const judge = card.answerers.users?.length ? '群主或站长' : '站长';
  const who = byMe ? '你' : result?.answered_by && card.answerers.users?.includes(result.answered_by) ? '群主' : '站长';
  const outsider = !answerer && !mine;
  const over = (v: Partial<CardView> & { title: string }): CardView =>
    line(outsider ? { title: '申请结束了', sub: `${name}没有新的权限`, mark: 'no', dim: true } : { dim: true, ...v });
  switch (status) {
    case 'pending': {
      const footRight = deadline(card.expires_at, now);
      if (answerer) {
        return { layout: 'open', title: card.title, sub: `来自 ${person(bot, resolve).site}`, footLeft: card.requested_by ? footLeft : '同意后随时可以收回', footRight };
      }
      if (canWithdraw(card, bot, viewer)) return line({ title: `等${judge}答复`, sub: `${name}想${list}`, footRight, extra: 'withdraw' });
      return line({ title: `${name}在申请 ${all.length} 项权限`, sub: list, footRight: `等${judge}答复` });
    }
    case 'answering':
      return line({ title: '正在处理', sub: list, mark: 'wait' });
    case 'approved': {
      const given = functionNames(card, result?.values?.functions);
      const names = given.join('、');
      if (lapsed) return line({ title: '权限到期了', sub: mine ? `需要时再叫${name}申请` : names, mark: 'late', dim: true, footRight: `${day(result!.expires_at!)}到期` });
      const footRight = result?.expires_at ? `${day(result.expires_at)}到期` : '';
      if (answerer) return line({ title: `${who}同意了`, sub: names, footLeft: `来自 ${person(bot, resolve).site}`, footRight, extra: 'revoke' });
      if (mine) return line({ title: `${who}同意了`, sub: given.length < all.length ? `只同意了${names}` : `再叫${name}一声就去做`, mark: 'ok', footRight });
      return line({ title: `${name}有了 ${given.length} 项权限`, sub: names, mark: 'ok' });
    }
    case 'rejected':
      return over({ title: `${who}没有同意`, sub: answerer ? '24 小时内不会再来问' : '24 小时以后可以再问', mark: 'no' });
    case 'expired':
      return over(answerer ? { title: '过期了，没有答复', sub: list, mark: 'late' } : { title: `${judge}没有答复`, sub: `需要时再叫${name}申请`, mark: 'late' });
    case 'revoked':
      return line({ title: outsider ? `${name}的权限收回了` : `${who}收回了权限`, sub: `${name}做不了这些事了`, mark: 'no', dim: true });
    default:
      return over({ title: '申请撤回了', sub: answerer ? '不用答复了' : list, mark: 'no' });
  }
}
