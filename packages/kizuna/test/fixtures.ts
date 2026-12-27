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
  title: '小助手想要 2 项权限',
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
      type: 'choice', id: 'duration', label: '给多久',
      options: [{ id: 'always', text: '一直' }, { id: '30d', text: '30 天' }, { id: '7d', text: '7 天' }],
      value: 'always',
    },
  ],
  actions: [{ id: 'approve', text: '同意' }, { id: 'reject', text: '不同意' }],
  answerers: { site_admin: 'site-b.example' },
  requested_by: ASKER.user,
  expires_at: '2027-01-10T06:00:00Z',
  ...over,
});

export const confirm = (over: Partial<CardState> = {}): CardState => ({
  version: 1,
  kind: 'confirm',
  title: '请“路过”离开？',
  image: { user: 'luguo@site-b.example' },
  blocks: [{ type: 'fields', items: [{ label: '原因', value: '连着发广告' }] }],
  actions: [{ id: 'approve', text: '请出去', style: 'danger' }, { id: 'reject', text: '算了' }],
  answerers: { users: [ASKER.user] },
  requested_by: ASKER.user,
  expires_at: '2026-12-27T06:30:00Z',
  ...over,
});
