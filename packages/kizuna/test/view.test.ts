import { describe, expect, it } from 'vitest';
import type { CardState, CardViewer } from '../src/index.js';
import { canAnswer, cardView, invalid, moment, supported } from '../src/view.js';
import { ASKER, BOT, confirm, grant, muteConfirm, muteGrant, NOW, OTHER, OWNER, people } from './fixtures.js';

const see = (card: CardState, viewer: CardViewer | null, now = NOW) => {
  const v = cardView(card, BOT, viewer, people, now);
  return { layout: v.layout, tag: v.tag, title: v.title, sub: v.sub, note: v.note, extra: v.extra, left: v.footLeft, right: v.footRight };
};
const at = (minute: number) => Date.parse('2026-12-27T06:00:00Z') + minute * 60_000;
const iso = (minute: number) => new Date(at(minute)).toISOString();
const clock = (minute: number) => moment(iso(minute), NOW);
const LIN = { user: 'lin@site-b.example' };
const grantEnded = (status: string, over = {}) => muteGrant({ result: { status: status as never, answered_by: LIN.user, at: iso(3), ...over } });
const confirmEnded = (status: string, over = {}) => muteConfirm({ result: { status: status as never, answered_by: ASKER.user, at: iso(4), ...over } });

describe('权限申请', () => {
  it('写明只授权、会不会接着办、什么时候答复', () => {
    expect(see(muteGrant(), LIN)).toMatchObject({
      layout: 'open', tag: '权限申请', title: '允许小助手在本群禁言？', sub: '只授予权限，不会立刻禁言',
      note: `${clock(10)} 前授权，会接着办这次禁言，执行前再请阿禾确认。`, left: '来自 半亩植物店', right: `${moment('2027-01-10T06:00:00Z', NOW)} 前答复`,
    });
    expect(see(muteGrant({ continue: { until: iso(10), confirm: false } }), LIN).note).toBe(`${clock(10)} 前授权，会接着办这次禁言。`);
    expect(see(grant(), OWNER)).toMatchObject({ sub: '只授予权限，不会立刻执行', note: undefined });
  });

  it('原要求过期后改说不会补做', () => {
    expect(see(muteGrant(), LIN, at(10)).note).toBe('原来的禁言要求已过期。现在授权只对以后有效，不会补做这次禁言。');
  });

  it('其他人看到等谁，发起人可以撤回', () => {
    expect(see(muteGrant(), OTHER)).toMatchObject({ layout: 'line', title: '等群主或站长授权', sub: '本群 · 禁言', left: '阿禾发起的', extra: undefined });
    expect(see(muteGrant(), ASKER)).toMatchObject({ title: '等群主或对方站长授权', left: '你发起的', extra: 'withdraw' });
    expect(see(muteGrant({ requested_by: LIN.user }), LIN)).toMatchObject({ layout: 'open', extra: 'withdraw' });
    expect(see(grant({ scope: 'site' }), null)).toMatchObject({ title: '等对方站长授权', sub: '全部聊天室 · 撤回消息、请人离开' });
  });

  it('只有持有方自己的站长能答复', () => {
    expect(canAnswer(grant(), { user: 'x@site-a.example', siteAdmin: true })).toBe(false);
    expect(canAnswer(grant(), { user: 'x@site-b.example' })).toBe(false);
    expect(canAnswer(grant(), { user: '', canAnswer: true })).toBe(true);
  });

  it('获准不写成已经做了，过了期限才获准的说明没有做', () => {
    const r = { values: { functions: ['member.mute'], duration: '7d' }, expires_at: '2027-01-03T06:00:00Z' };
    expect(see(grantEnded('approved', r), LIN)).toMatchObject({
      title: '已授予本群「禁言」权限', sub: '不等于已禁言，看后续消息', extra: 'revoke', left: '你授权', right: `权限有效至 ${moment(r.expires_at, NOW)}`,
    });
    expect(see(grantEnded('approved', r), ASKER)).toMatchObject({ extra: undefined, left: 'lin 授权' });
    expect(see(grantEnded('approved', { ...r, at: iso(18) }), ASKER)).toMatchObject({ title: '权限已获批，原操作已过期', sub: '没有禁言。仍需要的话，请阿禾重新 @小助手' });
    expect(see(grantEnded('approved', { ...r, expires_at: null }), LIN).right).toBe('长期有效');
    expect(see(grantEnded('approved', r), LIN, Date.parse('2027-01-03T06:00:01Z'))).toMatchObject({ title: '权限已到期', extra: undefined });
  });

  it('只同意其中几项时按实际同意的写', () => {
    const over = { result: { status: 'approved' as const, answered_by: OWNER.user, values: { functions: ['message.redact'] } } };
    expect(see(grant(over), OTHER)).toMatchObject({ title: '已授予本群「撤回消息」权限', sub: '' });
  });

  it('没有获准的都说明没有新增权限，也没有执行', () => {
    expect(see(grantEnded('rejected'), OTHER)).toMatchObject({ title: '没有授权', sub: '没有禁言，24 小时后可再申请', left: 'lin 答复', right: clock(3) });
    expect(see(grantEnded('withdrawn'), OTHER)).toMatchObject({ title: '申请已撤回', sub: '没有新增权限，也没有禁言', left: 'lin 撤回' });
    expect(see(grantEnded('withdrawn'), LIN)).toMatchObject({ title: '申请已撤回', left: '你撤回' });
    expect(see(grantEnded('expired'), OTHER)).toMatchObject({ title: '申请无人答复，已过期', sub: '没有新增权限，也没有禁言' });
    expect(see(grantEnded('revoked'), OTHER)).toMatchObject({ title: '权限已收回', sub: '小助手不能再在本群禁言' });
    expect(see(grant({ result: { status: 'withdrawn' } }), OTHER).sub).toBe('没有新增权限');
  });

  it('过了期限就不能再答复，不等持有方通知', () => {
    expect(see(grant(), OWNER, Date.parse('2027-01-10T06:00:00Z'))).toMatchObject({ layout: 'line', title: '申请无人答复，已过期' });
  });
});

describe('执行确认', () => {
  it('单次审批不能由发起人替自己批准，批准动作也不是执行完成', () => {
    const approval = muteConfirm({ title: '仅批准这一次：禁言「路过」？', answerers: { users: [OWNER.user], site_admin: 'site-b.example' } });
    expect(see(approval, ASKER)).toMatchObject({ layout: 'line', tag: '单次审批', title: '仅批准这一次：禁言「路过」', sub: '等群主或对方站长审批，还没有执行' });
    expect(see(approval, OWNER)).toMatchObject({ layout: 'open', title: '仅批准这一次：禁言「路过」？', left: '批准后仍须发起人确认' });
    expect(canAnswer({ ...approval, requested_by: OWNER.user }, OWNER)).toBe(false);
    expect(see({ ...approval, result: { status: 'answering' } }, ASKER)).toMatchObject({ sub: '本人确认后才能执行' });
  });

  it('仅显示本次勾选且明确委托或允许自动守护的功能', () => {
    const values = { functions: ['message.redact'], 'delegate.message.redact': true, 'delegate.member.kick': true, 'auto.message.redact': true, 'auto.member.kick': true };
    expect(see(grant({ result: { status: 'approved', values } }), OTHER).sub).toBe('已委托 site-a.example 站长指挥：撤回消息，已允许自动守护规则执行：撤回消息');
  });
  it('只有叫机器人的人能答复，其他人知道还没有执行', () => {
    expect(see(muteConfirm(), ASKER)).toMatchObject({ layout: 'open', tag: '执行确认', title: '禁言「路过」1 小时？', sub: '原因：连续发广告', left: '等阿禾确认', right: `${clock(30)} 前` });
    expect(see(muteConfirm(), OWNER)).toMatchObject({ layout: 'line', title: '禁言「路过」1 小时', sub: '等阿禾确认，还没有执行', left: '只有阿禾能确认', extra: undefined });
  });

  it('结果说清做没做、权限还在不在', () => {
    expect(see(confirmEnded('answering'), ASKER)).toMatchObject({ title: '正在禁言「路过」', sub: '还没有完成', left: '你确认的' });
    expect(see(confirmEnded('done', { note: '已禁言「路过」', effect_until: iso(64) }), OTHER)).toMatchObject({ title: '已禁言「路过」', sub: `${clock(64)} 解除`, left: '阿禾确认的', right: clock(4) });
    expect(see(confirmEnded('rejected'), OTHER)).toMatchObject({ title: '这次没有禁言', sub: '小助手的禁言权限仍保留', left: '阿禾点了算了' });
    expect(see(confirmEnded('failed', { note: '对方已经不在聊天室里' }), OTHER)).toMatchObject({ title: '没有禁言成功', sub: '对方已经不在聊天室里。小助手的权限仍保留' });
    expect(see(confirmEnded('expired', { answered_by: undefined }), OTHER)).toMatchObject({ title: '确认已过期，没有禁言', sub: '权限仍保留，需要时请阿禾重新 @小助手', left: '没人确认' });
    expect(see(confirmEnded('withdrawn', { note: '权限已收回，这次操作不会执行' }), OTHER)).toMatchObject({ title: '没有禁言', sub: '权限已收回，这次操作不会执行' });
  });

  it('旧版边车没有给出操作说法时仍能读懂', () => {
    const old = (status: string, note?: string) => muteConfirm({ function: undefined, subject: undefined, result: { status: status as never, note } });
    expect(see(old('answering'), OTHER)).toMatchObject({ title: '正在执行', sub: '禁言「路过」1 小时' });
    expect(see(old('done'), OTHER)).toMatchObject({ title: '已经完成', sub: '禁言「路过」1 小时' });
    expect(see(old('rejected'), OTHER)).toMatchObject({ title: '这次没有执行', sub: '小助手的权限仍保留' });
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
