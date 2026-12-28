// 卡片的数据结构，与 Kizuna 适配接口的 CardState 一致（ADR-0019）；字段说明见 api/adapter/v1/openapi.yaml。

/** 本包认识的卡片格式版本。 */
export const CARD_VERSION = 1;

export type CardStatus =
  | 'pending'
  | 'answering'
  | 'approved'
  | 'rejected'
  | 'done'
  | 'failed'
  | 'expired'
  | 'withdrawn'
  | 'revoked';

export type CardValue = string | number | boolean | string[];

export interface CardOption {
  id: string;
  text: string;
  hint?: string;
}

export interface CardBlock {
  type: 'text' | 'fields' | 'checks' | 'choice' | 'switch' | 'number' | 'input';
  /** 可填写元素的标识，也是答复里 `values` 的键。 */
  id?: string;
  label?: string;
  text?: string;
  /** 说这句话的用户的联邦地址；显示时会标明是对方的说法。 */
  from?: string;
  /** `at` 是 `value` 所说的时间，有时按查看者的时区显示。 */
  items?: { label: string; value: string; at?: string | null }[];
  options?: CardOption[];
  value?: CardValue;
  min?: number | null;
  max?: number | null;
  unit?: string;
  max_length?: number;
}

export interface CardAction {
  id: 'approve' | 'reject';
  text: string;
  style?: string;
}

export interface CardResult {
  status: CardStatus;
  answered_by?: string;
  values?: Record<string, CardValue>;
  /** 授权到期时间；省略表示一直有效。 */
  expires_at?: string | null;
  note?: string;
  /** 得出结果的时间。 */
  at?: string | null;
  /** 执行结果持续到的时间，例如解除禁言的时间。 */
  effect_until?: string | null;
}

/** 站点保存的 `kizuna.ext.card.create` 消息内容，原样交给组件即可。 */
export interface CardState {
  version: number;
  kind: 'grant' | 'confirm';
  title: string;
  image?: { user?: string; media_id?: string; alt?: string; url?: string };
  blocks: CardBlock[];
  actions: CardAction[];
  answerers: { users?: string[]; site_admin?: string };
  requested_by?: string;
  /** 委托操作还需来源站在本人确认时复查站长身份。 */
  require_origin_admin?: boolean;
  expires_at: string;
  reply_to?: string;
  /** 申请的范围；仅权限申请。 */
  scope?: 'room' | 'site';
  /** 功能名称，例如「禁言」；仅执行确认。 */
  function?: string;
  /** 这次操作的动宾说法，例如「禁言「路过」」；仅执行确认。 */
  subject?: string;
  /** 权限申请背后的原要求：`until` 之前获准才会接着办，`confirm` 表示执行前还要请 `asked_by` 确认。 */
  continue?: { until: string; asked_by?: string; confirm?: boolean } | null;
  result?: CardResult | null;
}

/** 当前查看者。没有登录时省略整个对象，只能看不能操作。 */
export interface CardViewer {
  /** 查看者的联邦地址（`name@domain`）。 */
  user: string;
  /** 查看者是否为本站的站点管理员。 */
  siteAdmin?: boolean;
  /** 直接当作答复者，用于已经另行核对过身份的管理页面。 */
  canAnswer?: boolean;
}

/** 显示一个用户需要的资料。 */
export interface CardPerson {
  name: string;
  avatar?: string;
  /** 所在网站的名称；省略时显示域名。 */
  site?: string;
}

/** 按联邦地址取得用户资料；返回空值时显示地址里的名字。 */
export type ResolveUser = (address: string) => CardPerson | null | undefined;

/** 答复，直接作为 `kizuna.ext.card.answer` 的 `action` 与 `values`。 */
export interface CardAnswer {
  action: 'approve' | 'reject';
  values?: Record<string, CardValue>;
}
