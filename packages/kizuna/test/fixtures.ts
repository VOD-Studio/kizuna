import type { CardState } from '../src/index.js';

export const BOT = 'helper@site-a.example';
export const NOW = Date.parse('2026-12-27T06:00:00Z');
export const OWNER = { user: 'shan@site-b.example', siteAdmin: true };
export const ASKER = { user: 'ahe@site-a.example' };
export const OTHER = { user: 'mujin@site-b.example' };

export const people = (address: string) =>
  ({
    [BOT]: { name: '小助手', site: '半亩植物店' },
    'ahe@site-a.example': { name: '阿禾' },
    'luguo@site-b.example': { name: '路过' },
  })[address];

export const grant = (over: Partial<CardState> = {}): CardState => ({
  version: 1,
  kind: 'grant',
  title: '允许小助手在本群使用 2 项功能？',
  scope: 'room',
  blocks: [
    { type: 'text', text: '想帮忙管管发广告的人', from: BOT },
    {
      type: 'checks', id: 'functions', label: '权限',
      options: [
        { id: 'message.redact', text: '撤回消息', hint: '撤回别人发的消息' },
        { id: 'member.kick', text: '请人离开', hint: '每次先问叫它的人' },
      ],
      value: ['message.redact', 'member.kick'],
    },
    {
      type: 'choice', id: 'duration', label: '有效期',
      options: [{ id: '7d', text: '7 天' }, { id: '30d', text: '30 天' }, { id: 'always', text: '一直' }],
      value: '7d',
    },
  ],
  actions: [{ id: 'approve', text: '授予权限' }, { id: 'reject', text: '不授权' }],
  answerers: { site_admin: 'site-b.example' },
  requested_by: ASKER.user,
  expires_at: '2027-01-10T06:00:00Z',
  ...over,
});

export const confirm = (over: Partial<CardState> = {}): CardState => ({
  version: 1,
  kind: 'confirm',
  title: '请「路过」离开？',
  function: '请人离开',
  subject: '请「路过」离开',
  image: { user: 'luguo@site-b.example' },
  blocks: [{ type: 'fields', items: [{ label: '原因', value: '连着发广告' }] }],
  actions: [{ id: 'approve', text: '请出去', style: 'danger' }, { id: 'reject', text: '算了' }],
  answerers: { users: [ASKER.user] },
  requested_by: ASKER.user,
  expires_at: '2026-12-27T06:30:00Z',
  ...over,
});

/** 有人叫小助手禁言，它因此只申请这一项。 */
export const muteGrant = (over: Partial<CardState> = {}): CardState => {
  const card = grant();
  return {
    ...card,
    title: '允许小助手在本群禁言？',
    blocks: [
      { type: 'text', text: '阿禾想把「路过」禁言 1 小时，原因是连续发广告。', from: BOT },
      { type: 'checks', id: 'functions', label: '功能', options: [{ id: 'member.mute', text: '禁言' }], value: ['member.mute'] },
      card.blocks[2],
    ],
    answerers: { site_admin: 'site-b.example', users: ['lin@site-b.example'] },
    continue: { until: '2026-12-27T06:10:00Z', asked_by: ASKER.user, confirm: true },
    ...over,
  };
};

export const muteConfirm = (over: Partial<CardState> = {}): CardState =>
  confirm({
    title: '禁言「路过」1 小时？',
    function: '禁言',
    subject: '禁言「路过」',
    blocks: [
      { type: 'fields', items: [{ label: '原因', value: '连续发广告' }] },
      { type: 'text', text: '点「禁言 1 小时」后马上执行，从那时开始计时。点「算了」只取消这一次。' },
    ],
    actions: [{ id: 'approve', text: '禁言 1 小时' }, { id: 'reject', text: '算了' }],
    ...over,
  });
