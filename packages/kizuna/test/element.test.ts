import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { type CardAnswerDetail, type CardState, type CardViewer, KizunaCard } from '../src/index.js';
import { ASKER, BOT, confirm, grant, muteConfirm, muteGrant, NOW, OTHER, OWNER, people } from './fixtures.js';

beforeEach(() => void vi.useFakeTimers({ now: NOW, toFake: ['Date', 'setTimeout', 'clearTimeout'] }));
afterEach(() => {
  document.body.replaceChildren();
  vi.useRealTimers();
});

const settle = async () => {
  for (let i = 0; i < 5; i++) await Promise.resolve();
};

async function mount(card: CardState, viewer: CardViewer | null) {
  const node = document.createElement('kizuna-card');
  Object.assign(node, { card, viewer, bot: BOT, resolveUser: people, fallback: '机器人发来一张卡片' });
  document.body.append(node);
  await settle();
  const $ = (q: string) => node.shadowRoot!.querySelector<HTMLElement>(q);
  return { node, $, click: (key: string) => $(`[data-key="${key}"]`)!.click() };
}

it('把选择的内容交给网站，成功后等结果，不能再点', async () => {
  const { node, $, click } = await mount(grant(), OWNER);
  const got: CardAnswerDetail[] = [];
  node.addEventListener('kizuna-answer', (e) => {
    got.push(e.detail);
    e.detail.waitUntil(Promise.resolve());
  });
  click('functions:member.kick');
  click('duration:7d');
  click('approve');
  await settle();
  expect(got[0]).toMatchObject({ action: 'approve', values: { functions: ['message.redact'], duration: '7d' } });
  expect(($('[data-key="approve"]') as HTMLButtonElement).disabled).toBe(true);
  click('approve');
  expect(got).toHaveLength(1);
  node.card = grant({ result: { status: 'approved', answered_by: OWNER.user, values: { functions: ['message.redact'] } } });
  await settle();
  expect($('h3')!.textContent).toBe('已授予本群「撤回消息」权限');
  expect(($('[data-key="revoke"]') as HTMLButtonElement).disabled).toBe(false);
});

it('不同意时不带填写内容', async () => {
  const { node, click } = await mount(grant(), OWNER);
  const on = vi.fn();
  node.addEventListener('kizuna-answer', (e) => on(e.detail.action, e.detail.values));
  click('reject');
  expect(on).toHaveBeenCalledWith('reject', undefined);
});

it('失败时恢复按钮、说明原因，保留已选内容', async () => {
  const { node, $, click } = await mount(grant(), OWNER);
  node.addEventListener('kizuna-answer', (e) => e.detail.waitUntil(Promise.reject(new Error('网络断开了'))));
  click('duration:30d');
  click('approve');
  await settle();
  expect($('.error')!.textContent).toBe('网络断开了');
  expect(($('[data-key="approve"]') as HTMLButtonElement).disabled).toBe(false);
  expect($('[data-key="duration:30d"]')!.getAttribute('aria-checked')).toBe('true');
});

it('一项都没选时不提交', async () => {
  const { node, $, click } = await mount(grant(), OWNER);
  const on = vi.fn();
  node.addEventListener('kizuna-answer', on);
  click('functions:member.kick');
  click('functions:message.redact');
  click('approve');
  expect(on).not.toHaveBeenCalled();
  expect($('.error')!.textContent).toBe('至少选一项');
});

it('其他成员没有任何按钮', async () => {
  const { node } = await mount(grant(), OTHER);
  expect(node.shadowRoot!.querySelectorAll('button')).toHaveLength(0);
  expect(node.answerable).toBe(false);
});

it('重复传入同一张卡片时保留填写内容与焦点', async () => {
  const { node, $, click } = await mount(grant(), OWNER);
  click('functions:member.kick');
  $('[data-key="functions:member.kick"]')!.focus();
  node.card = grant();
  await settle();
  expect($('[data-key="functions:member.kick"]')!.getAttribute('aria-checked')).toBe('false');
  expect(node.shadowRoot!.activeElement?.getAttribute('data-key')).toBe('functions:member.kick');
});

it('方向键切换单选', async () => {
  const { $ } = await mount(grant(), OWNER);
  $('[data-key="duration:7d"]')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', cancelable: true }));
  expect($('[data-key="duration:always"]')!.getAttribute('aria-checked')).toBe('true');
});

it('到期时自己收起按钮', async () => {
  const { $ } = await mount(confirm(), ASKER);
  expect($('[data-key="approve"]')).not.toBeNull();
  vi.advanceTimersByTime(30 * 60_000 + 100);
  expect($('[data-key="approve"]')).toBeNull();
  expect($('h3')!.textContent).toBe('确认已过期，没有请人离开');
});

it('对方给的文字不会变成 HTML', async () => {
  const { node, $ } = await mount(confirm({ title: '<img src=x onerror=alert(1)>', blocks: [{ type: 'text', text: '<b>x</b>', from: BOT }] }), ASKER);
  expect(node.shadowRoot!.querySelector('img, b')).toBeNull();
  expect($('h3')!.textContent).toBe('<img src=x onerror=alert(1)>');
  expect($('.say small')!.textContent).toBe('小助手 说');
});

it('不认识的卡片只显示回退文本', async () => {
  const { node, $ } = await mount(grant({ version: 9 }), OWNER);
  expect($('.fallback')!.textContent).toBe('机器人发来一张卡片');
  expect(node.shadowRoot!.querySelector('button')).toBeNull();
});

it('注册之前设置的属性仍然有效', async () => {
  const node = document.createElement('kizuna-card');
  for (const [key, value] of Object.entries({ card: grant(), viewer: OWNER, bot: BOT })) Object.defineProperty(node, key, { value, configurable: true, writable: true, enumerable: true });
  document.body.append(node);
  await settle();
  expect(node.shadowRoot!.querySelector('h3')!.textContent).toBe('允许小助手在本群使用 2 项功能？');
  expect(node).toBeInstanceOf(KizunaCard);
});

it('只申请一项时不用勾选，提交时仍带上它', async () => {
  const { node, $, click } = await mount(muteGrant(), OWNER);
  const got: CardAnswerDetail[] = [];
  node.addEventListener('kizuna-answer', (e) => void got.push(e.detail));
  expect($('[role="checkbox"]')).toBeNull();
  click('approve');
  expect(got[0].values).toEqual({ functions: ['member.mute'], duration: '7d' });
});

it('原要求过期时自己换掉说明，不丢已选的期限', async () => {
  const { $, click } = await mount(muteGrant(), OWNER);
  click('duration:30d');
  expect($('.note')!.textContent).toContain('会接着办这次禁言');
  vi.advanceTimersByTime(10 * 60_000 + 100);
  expect($('.note')!.textContent).toContain('不会补做这次禁言');
  expect($('[data-key="duration:30d"]')!.getAttribute('aria-checked')).toBe('true');
});

it('明细里的时间按查看者的时区显示', async () => {
  const card = muteConfirm({ blocks: [{ type: 'fields', items: [{ label: '解除时间', value: '2026-12-27 09:05 UTC', at: '2026-12-27T09:05:00Z' }] }] });
  const { $ } = await mount(card, ASKER);
  expect($('dd')!.textContent).toMatch(/^\d\d:05$/);
});

it('委托开关归入独立分组并用简洁功能名展示，取消勾选功能时同步弱化', async () => {
  const base = grant();
  const card = grant({
    blocks: [
      ...base.blocks,
      { type: 'switch', id: 'delegate.message.redact', label: '另允许 site-a.example 的站长在非群管时指挥「撤回消息」（仅限已勾选功能，仍须本人确认）', value: false },
      { type: 'switch', id: 'delegate.member.kick', label: '另允许 site-a.example 的站长在非群管时指挥「请人离开」（仅限已勾选功能，仍须本人确认）', value: false },
    ],
  });
  const { node, $, click } = await mount(card, OWNER);
  expect($('.delegates-head')!.textContent).toContain('另允许 site-a.example 站长在非群管时指挥');
  expect($('[data-key="delegate.message.redact"] span')!.textContent).toBe('撤回消息');
  expect($('[data-key="delegate.member.kick"] span')!.textContent).toBe('请人离开');
  const got: CardAnswerDetail[] = [];
  node.addEventListener('kizuna-answer', (e) => void got.push(e.detail));
  click('functions:member.kick');
  expect($('[data-key="delegate.member.kick"]')!.classList.contains('off')).toBe(true);
  expect($('[data-key="delegate.message.redact"]')!.classList.contains('off')).toBe(false);
  click('delegate.message.redact');
  click('approve');
  expect(got[0].values).toEqual({
    functions: ['message.redact'],
    duration: '7d',
    'delegate.message.redact': true,
    'delegate.member.kick': false,
  });
});

it('自动守护开关独立分组并与勾选功能联动', async () => {
  const base = grant();
  const card = grant({
    blocks: [
      ...base.blocks,
      { type: 'switch', id: 'auto.member.kick', label: '另允许按预先约定的自动守护规则免确认执行「请人离开」（仅限已勾选功能）', value: false },
    ],
  });
  const { node, $, click } = await mount(card, OWNER);
  expect($('[data-key="auto.member.kick"] span')!.textContent).toBe('请人离开');
  const got: CardAnswerDetail[] = [];
  node.addEventListener('kizuna-answer', (e) => void got.push(e.detail));
  click('auto.member.kick');
  click('approve');
  expect(got[0].values).toMatchObject({ 'auto.member.kick': true });
});
