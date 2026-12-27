import { describe, expect, it } from 'vitest';
import type { CardState, CardViewer } from '../src/index.js';
import { canAnswer, cardView, invalid, supported } from '../src/view.js';
import { ASKER, BOT, confirm, grant, NOW, OTHER, OWNER, people } from './fixtures.js';

const see = (card: CardState, viewer: CardViewer | null, now = NOW) => {
  const v = cardView(card, BOT, viewer, people, now);
  return { layout: v.layout, title: v.title, sub: v.sub, extra: v.extra, right: v.footRight };
};
const ended = (status: string, over = {}) => grant({ result: { status: status as never, ...over } });

describe('权限申请', () => {
  it('答复前三种查看者各看各的', () => {
    expect(see(grant(), OWNER)).toMatchObject({ layout: 'open', title: '小助手想要 2 项权限', sub: '来自 半亩植物店', right: '1 月 10 日前有效' });
    expect(see(grant(), ASKER)).toMatchObject({ layout: 'line', title: '等站长答复', extra: 'withdraw', right: '1 月 10 日前有效' });
    expect(see(grant(), OTHER)).toMatchObject({ layout: 'line', title: '小助手在申请 2 项权限', extra: undefined, right: '等站长答复' });
    expect(see(grant(), null)).toEqual(see(grant(), OTHER));
  });

  it('只有持有方自己的站长能答复', () => {
    expect(canAnswer(grant(), { user: 'x@site-a.example', siteAdmin: true })).toBe(false);
    expect(canAnswer(grant(), { user: 'x@site-b.example' })).toBe(false);
    expect(canAnswer(grant(), { user: '', canAnswer: true })).toBe(true);
  });

  it('同意后答复者能收回，期限只在有的时候显示', () => {
    const r = { answered_by: OWNER.user, values: { functions: ['message.redact'], duration: '7d' }, expires_at: '2027-01-03T06:00:00Z' };
    expect(see(ended('approved', r), OWNER)).toMatchObject({ title: '你同意了', sub: '撤回消息', extra: 'revoke', right: '1 月 3 日到期' });
    expect(see(ended('approved', r), ASKER)).toMatchObject({ title: '站长同意了', sub: '只同意了撤回消息', right: '1 月 3 日到期' });
    expect(see(ended('approved', r), OTHER)).toMatchObject({ title: '小助手有了 1 项权限', right: '' });
    expect(see(ended('approved', { ...r, expires_at: null }), OWNER).right).toBe('');
    expect(see(ended('approved', r), OWNER, Date.parse('2027-01-03T06:00:01Z'))).toMatchObject({ title: '权限到期了', extra: undefined });
  });

  it('没有结果的申请不告诉其他成员原因', () => {
    for (const s of ['rejected', 'expired', 'withdrawn']) expect(see(ended(s), OTHER).title).toBe('申请结束了');
    expect(see(ended('rejected', { answered_by: OWNER.user }), OWNER).title).toBe('你没有同意');
    expect(see(ended('rejected'), ASKER)).toMatchObject({ title: '站长没有同意', sub: '24 小时以后可以再问' });
    expect(see(ended('revoked'), OTHER).title).toBe('小助手的权限收回了');
  });

  it('过了期限就不能再答复，不等持有方通知', () => {
    expect(see(grant(), OWNER, Date.parse('2027-01-10T06:00:00Z'))).toMatchObject({ layout: 'line', title: '过期了，没有答复' });
  });
});

describe('执行确认', () => {
  it('只有叫机器人的人能答复', () => {
    expect(see(confirm(), ASKER).layout).toBe('open');
    expect(see(confirm(), OWNER)).toMatchObject({ layout: 'line', sub: '原因：连着发广告', right: '等阿禾答复', extra: undefined });
  });

  it('显示结果', () => {
    expect(see(confirm({ result: { status: 'done', note: '已经请出去了' } }), OTHER).title).toBe('已经请出去了');
    expect(see(confirm({ result: { status: 'failed', note: '路过是房间管理员' } }), OTHER)).toMatchObject({ title: '没有做成', sub: '路过是房间管理员' });
    expect(see(confirm({ result: { status: 'answering' } }), ASKER).title).toBe('正在处理');
  });
});

it('不认识的版本、元素和按钮一律不显示卡片', () => {
  expect(supported(grant())).toBe(true);
  expect(supported(grant({ version: 2 }))).toBe(false);
  expect(supported(grant({ blocks: [{ type: 'map' as never }] }))).toBe(false);
  expect(supported(grant({ actions: [{ id: 'later' as never, text: '以后' }] }))).toBe(false);
  expect(supported(undefined)).toBe(false);
});

it('提交前检查填写的内容', () => {
  expect(invalid(grant(), { functions: [], duration: '7d' })).toBe('至少选一项');
  const card = confirm({ blocks: [{ type: 'number', id: 'days', label: '几天', value: 1, min: 1, max: 30 }, { type: 'input', id: 'note', label: '说明', value: '', max_length: 3 }] });
  expect(invalid(card, { days: 31, note: '' })).toBe('“几天”不能大于 30');
  expect(invalid(card, { days: NaN, note: '' })).toBe('“几天”要填数字');
  expect(invalid(card, { days: 2, note: '😀😀😀' })).toBe('');
  expect(invalid(card, { days: 2, note: '一二三四' })).toBe('“说明”最多 3 字');
});
