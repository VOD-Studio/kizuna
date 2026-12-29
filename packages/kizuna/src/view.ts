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
  /** 说明这是授予权限还是确认执行，两种卡片不能混淆。 */
  tag: '权限申请' | '单次审批' | '执行确认';
  title: string;
  sub: string;
  /** 只在 `open` 时出现：现在答复会发生什么。 */
  note?: string;
  mark?: Mark;
  /** 已经结束且没有新的结果，图片变灰。 */
  dim?: boolean;
  /** 结果下方的操作。 */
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
  if (card.kind === 'confirm' && card.answerers.site_admin && viewer.user === card.requested_by) return false;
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

/** 当天只写时间，其他日子写明日期和时间。 */
export function moment(at: string, now: number): string {
  const d = new Date(at);
  const time = `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
  return d.toDateString() === new Date(now).toDateString() ? time : `${d.getMonth() + 1} 月 ${d.getDate()} 日 ${time}`;
}

/** 列出申请的功能；`picked` 限定为实际同意的几项。 */
function functionNames(card: CardState, picked?: CardValue): string[] {
  const options = card.blocks.find((b) => b.type === 'checks' && b.id === 'functions')?.options ?? [];
  return options.filter((o) => !Array.isArray(picked) || picked.includes(o.id)).map((o) => o.text);
}

/** 操作对象等只有一条的短明细直接放在标题下面，不再列表。 */
export function lead(card: CardState): CardBlock | undefined {
  const b = card.kind === 'confirm' ? card.blocks.find((x) => x.type === 'fields') : undefined;
  const item = b?.items?.length === 1 ? b.items[0] : undefined;
  return item && !item.at && [...item.value].length <= 40 && !item.value.includes('\n') ? b : undefined;
}

export function cardView(card: CardState, bot: string, viewer: CardViewer | null | undefined, resolve: ResolveUser | undefined, now: number): CardView {
  const called = (address: string | undefined): string => (address ? person(address, resolve).name : '');
  const name = called(bot);
  const mine = !!viewer && viewer.user === card.requested_by;
  const answerer = canAnswer(card, viewer);
  const result = card.result;
  let status: CardStatus = result?.status ?? 'pending';
  // 到期由各站自己判断：持有方的过期通知可能稍后才到，授权到期则不另行通知。
  if (status === 'pending' && now >= Date.parse(card.expires_at)) status = 'expired';
  const by = result?.answered_by;
  /** 谁做了这个答复。 */
  const did = (what: string): string => (viewer && by === viewer.user ? `你${what}` : by ? glue(called(by), what) : `站长${what}`);
  const asked = mine ? '你发起的' : card.requested_by ? glue(called(card.requested_by), '发起的') : `来自 ${person(bot, resolve).site}`;
  const footRight = result?.at ? moment(result.at, now) : '';
  const line = (v: Partial<CardView> & { title: string }): CardView => ({
    layout: 'line', tag: card.kind === 'grant' ? '权限申请' : '执行确认', sub: '', footLeft: asked, footRight, ...v,
  });
  const join = (...parts: (string | undefined | false)[]): string => parts.filter(Boolean).join('，');

  if (card.kind === 'confirm') {
    const asker = called(card.requested_by) || '发起人';
    if (card.answerers.site_admin && (status === 'pending' || status === 'answering')) {
      const owner = viewer && domainOf(viewer.user) === card.answerers.site_admin ? '站长' : '对方站长';
      const judge = card.answerers.users?.length ? `群主或${owner}` : owner;
      if (status === 'answering') {
        return line({ tag: '单次审批', title: '已答复，等待最终结果', sub: '本人确认后才能执行', mark: 'wait', footLeft: asked });
      }
      return line({
        tag: '单次审批', layout: answerer ? 'open' : 'line', title: answerer ? card.title : card.title.replace(/[？?]$/, ''),
        sub: answerer ? `${glue(asker, '发起')}，不会授予长期权限` : `等${judge}审批，还没有执行`,
        footLeft: '批准后仍须发起人确认', footRight: `${moment(card.expires_at, now)} 前`,
      });
    }
    const plain = card.title.replace(/[？?]$/, '');
    const fn = card.function ?? '';
    const kept = fn ? `${glue(name, '的')}${fn}权限仍保留` : `${glue(name, '的')}权限仍保留`;
    switch (status) {
      case 'pending': {
        const right = `${moment(card.expires_at, now)} 前`;
        const item = lead(card)?.items?.[0];
        return answerer
          ? line({ layout: 'open', title: card.title, sub: item ? `${item.label}：${item.value}` : '', footLeft: glue(`等${asker}`, '确认'), footRight: right })
          : line({ title: plain, sub: `${glue(`等${asker}`, '确认')}，还没有执行`, footLeft: glue(`只有${asker}`, '能确认'), footRight: right });
      }
      case 'answering':
        return line({ title: card.subject ? `正在${card.subject}` : '正在执行', sub: card.subject ? '还没有完成' : plain, mark: 'wait', footLeft: did('确认的') });
      case 'done':
        return line({
          title: result?.note || (card.subject ? `已${card.subject}` : '已经完成'), mark: 'ok', footLeft: did('确认的'),
          sub: result?.effect_until ? `${moment(result.effect_until, now)} 解除` : result?.note || card.subject ? '' : plain,
        });
      case 'failed':
        return line({ title: !fn ? '没有做成' : fn.length > 3 ? `${fn}没有成功` : `没有${fn}成功`, sub: `${result?.note || plain}。${glue(name, '的')}权限仍保留`, mark: 'bad', footLeft: did('确认的') });
      case 'rejected':
        return line({ title: `这次没有${fn || '执行'}`, sub: kept, mark: 'no', dim: true, footLeft: did('点了算了') });
      case 'expired':
        return line({
          title: `确认已过期，没有${fn || '执行'}`, sub: `权限仍保留，需要时${glue(`请${asker}`, '重新')} @${name}`, mark: 'late', dim: true,
          footLeft: '没人确认', footRight: footRight || moment(card.expires_at, now),
        });
      default:
        return line({ title: `没有${fn || '执行'}`, sub: result?.note || '这次操作已经取消', mark: 'no', dim: true });
    }
  }

  const all = functionNames(card);
  const list = all.join('、');
  const here = !!viewer && domainOf(viewer.user) === card.answerers.site_admin;
  const owner = here ? '站长' : '对方站长';
  const judge = card.answerers.users?.length ? `群主或${owner}` : owner;
  const place = card.scope === 'room' ? '本群' : card.scope === 'site' ? '全部聊天室' : '';
  const plan = card.continue;
  const fn = all.length === 1 ? all[0] : '';
  // 只有别人叫它做事才来申请的，结果里才需要交代那件事没有做。
  const undone = plan && fn ? `没有${fn}` : '';
  const asker = called(plan?.asked_by) || called(card.requested_by) || '发起人';
  switch (status) {
    case 'pending': {
      const until = `${moment(card.expires_at, now)} 前`;
      if (answerer) {
        const next = plan && fn ? (now < Date.parse(plan.until)
          ? `${moment(plan.until, now)} 前授权，会接着办这次${fn}${plan.confirm ? `，执行前再请${glue(asker, '确认')}` : ''}。`
          : `原来的${fn}要求已过期。现在授权只对以后有效，不会补做这次${fn}。`) : undefined;
        return line({
          layout: 'open', title: card.title, sub: `只授予权限，不会立刻${fn || '执行'}`, note: next,
          extra: canWithdraw(card, bot, viewer) ? 'withdraw' : undefined,
          footLeft: `来自 ${person(bot, resolve).site}`, footRight: `${until}答复`,
        });
      }
      return line({
        title: `等${judge}授权`, sub: [place, list].filter(Boolean).join(' · '), footRight: until,
        extra: canWithdraw(card, bot, viewer) ? 'withdraw' : undefined,
      });
    }
    case 'answering':
      return line({ title: '正在处理', sub: list, mark: 'wait' });
    case 'approved': {
      const given = functionNames(card, result?.values?.functions);
      const until = result?.expires_at;
      if (until && now >= Date.parse(until)) {
        return line({ title: '权限已到期', sub: `${glue(name, '不能再')}${place && `在${place}`}使用：${given.join('、')}`, mark: 'late', dim: true, footLeft: did('授权'), footRight: `${moment(until, now)} 到期` });
      }
      const single = given.length === 1;
      const delegated = result?.values?.functions;
      const delegatedNames = Array.isArray(delegated) ? functionNames(card, delegated.filter((id) => result?.values?.[`delegate.${id}`] === true)) : [];
      const automatedNames = Array.isArray(delegated) ? functionNames(card, delegated.filter((id) => result?.values?.[`auto.${id}`] === true)) : [];
      const delegation = delegatedNames.length ? `已委托 ${domainOf(bot)} 站长指挥：${delegatedNames.join('、')}` : '';
      const automation = automatedNames.length ? `已允许自动守护规则执行：${automatedNames.join('、')}` : '';
      const late = !!plan && !!result?.at && Date.parse(result.at) >= Date.parse(plan.until);
      return line({
        title: late ? '权限已获批，原操作已过期' : single ? `已授予${place}「${given[0]}」权限` : `已授予${place} ${given.length} 项权限`,
        sub: join(late ? `${undone}。仍需要的话，${glue(`请${asker}`, '重新')} @${name}` : plan && fn ? `不等于已${fn}，看后续消息` : single ? '' : given.join('、'), delegation, automation),
        mark: 'ok', footLeft: did('授权'), footRight: until ? `权限有效至 ${moment(until, now)}` : '长期有效', extra: answerer ? 'revoke' : undefined,
      });
    }
    case 'rejected':
      return line({ title: '没有授权', sub: join(undone, '24 小时后可再申请'), mark: 'no', dim: true, footLeft: did('答复') });
    case 'expired':
      return line({ title: '申请无人答复，已过期', sub: join('没有新增权限', undone && `也${undone}`), mark: 'late', dim: true, footRight: footRight || moment(card.expires_at, now) });
    case 'revoked':
      return line({ title: '权限已收回', sub: `${glue(name, '不能再')}${place && `在${place}`}${fn || '使用这些功能'}`, mark: 'no', dim: true, footLeft: did('收回') });
    default:
      return line({
        title: '申请已撤回',
        sub: join('没有新增权限', undone && `也${undone}`),
        mark: 'no',
        dim: true,
        footLeft: by ? did('撤回') : card.requested_by ? glue(called(card.requested_by), '撤回') : asked,
      });
  }
}
