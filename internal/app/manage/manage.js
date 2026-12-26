// 授权页面：读取并修改别的网站的机器人在这里的权限。文字一律用 textContent 写入，机器人名字与理由来自对方站点，不可信。
'use strict';

const NAMES = {
  'member.kick': ['请人离开', '把人请出聊天室，之后还能再进来'],
  'member.mute': ['禁言', '一段时间内不能发言，也能提前解除'],
  'message.redact': ['撤回消息', '撤回别人发的消息'],
  'room.pins': ['置顶消息', '把消息放在聊天室顶上，也能取下'],
  'room.update': ['改群资料', '名字、头像和简介'],
};
const nameOf = (f) => (NAMES[f] || [f])[0];

const view = document.getElementById('view');
const toastBox = document.getElementById('toast');
let data = null;
let current = '';
let skipped = new Set(); // 申请里被去掉的项，键为「房间 操作」。
let busy = false;
let toastTimer = 0;

function el(tag, props, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (k === 'on') node.addEventListener('click', v);
    else if (k in node) node[k] = v;
    else node.setAttribute(k, v);
  }
  node.append(...children.filter((c) => c !== null && c !== undefined && c !== false));
  return node;
}

function toast(text) {
  toastBox.textContent = text;
  toastBox.classList.add('on');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => toastBox.classList.remove('on'), 3200);
}

async function call(method, path, body) {
  const res = await fetch('api/' + path, {
    method, headers: { 'X-Kizuna-Manage': '1', 'Content-Type': 'application/json' }, body: body && JSON.stringify(body),
  });
  if (res.status === 401) throw new Error('login');
  if (res.status === 204) return null;
  const json = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(json.error?.message || String(res.status));
  return json;
}

const scope = (room) => (room.room_id ? '聊天室“' + (room.room_name || room.room_id) + '”' : '全部聊天室');
const siteGrant = (bot) => bot.grants.find((g) => !g.room_id) || { functions: [], all: false };

function summary(bot) {
  if (bot.requests.length) {
    const all = bot.requests.some((r) => r.all);
    return all ? '想要全部权限' : '想要 ' + new Set(bot.requests.flatMap((r) => r.functions)).size + ' 项';
  }
  if (siteGrant(bot).all) return '全部权限';
  const n = new Set(bot.grants.flatMap((g) => (g.all ? data.functions.map((f) => f.name) : g.functions))).size;
  return n ? '能做 ' + n + ' 项' : '还没有权限';
}

// act 提交一次修改；期间整页不再接受点击，结果以服务器返回的为准。
async function act(method, path, body, done) {
  if (busy) return;
  busy = true;
  try {
    data = await call(method, path, body);
    toast(done);
  } catch (err) {
    if (err.message === 'login') return showLogin();
    toast('没有成功：' + err.message);
  } finally {
    busy = false;
  }
  render();
}

function request(bot, r) {
  const wanted = r.all ? data.functions.map((f) => f.name) : r.functions;
  const key = (f) => r.room_id + ' ' + f;
  const picked = wanted.filter((f) => !skipped.has(key(f)));
  // 申请“全部”且一项没去掉时，才连以后新增的也给。
  const all = r.all && picked.length === wanted.length;
  const answer = (approve) => act('POST', 'decide', {
    bot: bot.bot, room: r.room_id || undefined, approve, functions: approve && !all ? picked : undefined, all: approve && all,
  }, approve ? '同意了，' + bot.display_name + '现在就能用' : '没有同意，' + bot.display_name + '会知道');
  return el('section', { className: 'ask' },
    el('div', { className: 'by' }, face(bot), el('div', {},
      el('b', {}, bot.display_name + (r.all ? '想要全部权限' : '想要 ' + wanted.length + ' 项权限')),
      el('small', {}, '来自 ' + bot.server + '，用在' + scope(r)))),
    r.reason && el('p', { className: 'why' }, r.reason),
    el('div', { className: 'picks' }, ...wanted.map((f) => el('button', {
      type: 'button', className: 'pick', role: 'checkbox', 'aria-checked': String(picked.includes(f)),
      on: () => { skipped.has(key(f)) ? skipped.delete(key(f)) : skipped.add(key(f)); render(); },
    }, el('i', { 'aria-hidden': 'true' }, '✓'), nameOf(f)))),
    all && el('small', {}, '也包括以后新增的功能'),
    el('div', { className: 'acts' },
      el('button', { type: 'button', className: 'go yes', disabled: !picked.length, on: () => answer(true) }, all ? '全部同意' : '同意 ' + picked.length + ' 项'),
      el('button', { type: 'button', className: 'go', on: () => answer(false) }, '不同意')));
}

const face = (bot) => el('span', { className: 'face', 'aria-hidden': 'true' }, [...bot.display_name][0] || '?');

function toggle(on, wide, flip, title, ...lines) {
  return el('button', { type: 'button', role: 'switch', 'aria-checked': String(on), className: wide ? 'sw wide' : 'sw', on: flip },
    el('span', {}, el('b', {}, title), ...lines), el('i', { 'aria-hidden': 'true' }));
}

function detail(bot) {
  const g = siteGrant(bot);
  const put = (functions, all, done, room) => act('PUT', 'bots', { bot: bot.bot, room, functions, all }, done);
  const rooms = bot.grants.filter((x) => x.room_id);
  const when = new Intl.DateTimeFormat('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  return el('section', { className: 'detail' },
    ...bot.requests.map((r) => request(bot, r)),
    el('h3', {}, bot.display_name + '能在这里做的事'),
    toggle(g.all, true, () => put([], !g.all, g.all ? '都收回了' : '全部允许了'), '全部允许', el('small', {}, '包括以后新增的功能')),
    el('ul', { className: 'fns' }, ...data.functions.map((f) => {
      const on = g.all || g.functions.includes(f.name);
      const have = g.all ? data.functions.map((x) => x.name) : g.functions;
      const next = on ? have.filter((x) => x !== f.name) : [...have, f.name];
      return el('li', {}, toggle(on, false, () => put(next, false, (on ? '收回了“' : '允许了“') + nameOf(f.name) + '”'), nameOf(f.name),
        el('small', {}, (NAMES[f.name] || [])[1] || ''), f.confirm && el('small', { className: 'first' }, '每次先问叫它的人')));
    })),
    rooms.length > 0 && el('h3', {}, '只在这些聊天室里'),
    rooms.length > 0 && el('ul', { className: 'rooms' }, ...rooms.map((x) => el('li', {},
      el('span', {}, el('b', {}, x.room_name || x.room_id), el('small', {}, x.all ? '全部权限' : x.functions.map(nameOf).join('、'))),
      el('button', { type: 'button', className: 'go', on: () => put([], false, '收回了', x.room_id) }, '收回')))),
    el('h3', {}, '最近做过的事'),
    bot.uses.length
      ? el('ul', { className: 'log' }, ...bot.uses.map((u) => el('li', {},
        el('time', { dateTime: u.at }, when.format(new Date(u.at))), el('span', {}, u.summary || nameOf(u.function)),
        el('em', {}, u.asked_by.split('@')[0] + ' 让它做的'))))
      : el('p', { className: 'none' }, '还没有做过什么'));
}

function render() {
  const bots = data.items;
  if (!bots.length) {
    view.replaceChildren(el('p', { className: 'empty none' }, '还没有机器人申请过权限。别的网站的机器人进到你的聊天室后，可以向你申请帮忙管理；申请会出现在这里，同意之前它什么也做不了。'));
    return;
  }
  const bot = bots.find((b) => b.bot === current) || bots[0];
  current = bot.bot;
  // 重画后把焦点放回同一个控件，键盘操作不会中断。
  const index = [...view.querySelectorAll('button')].indexOf(document.activeElement);
  const scrolled = view.querySelector('.bots')?.scrollLeft || 0;
  view.replaceChildren(el('div', { className: 'cols' },
    el('section', { className: 'bots', 'aria-label': '机器人' }, ...bots.map((b) => el('button', {
      type: 'button', className: 'bot', 'aria-pressed': String(b === bot), on: () => { current = b.bot; skipped = new Set(); render(); },
    }, face(b), el('span', {}, el('b', {}, b.display_name), el('small', {}, summary(b) + '，' + b.server)),
    b.requests.length > 0 && el('span', { className: 'dot', role: 'img', 'aria-label': '有新的申请' })))),
    detail(bot)));
  view.querySelector('.bots').scrollLeft = scrolled;
  if (index >= 0) view.querySelectorAll('button')[index]?.focus({ preventScroll: true });
}

function showLogin() {
  view.replaceChildren(el('div', { className: 'empty' },
    el('p', {}, '这个页面只给站长看。请用一次性链接打开：'),
    el('p', { className: 'none' }, '在边车所在的机器上运行 ', el('code', {}, 'kizuna grants link'), '，打开它给出的地址。链接 15 分钟内有效，只能用一次；打开后这个浏览器 30 天内不用再登录。')));
}

async function start() {
  const code = location.hash.slice(1);
  if (code) {
    history.replaceState(null, '', location.pathname);
    await call('POST', 'login', { code }).catch(() => {}); // 链接用过时，已登录的浏览器仍能继续。
  }
  try {
    data = await call('GET', 'bots');
    render();
  } catch (err) {
    if (err.message === 'login') showLogin();
    else view.replaceChildren(el('p', { className: 'empty none' }, '暂时读不到，请稍后刷新。'));
  }
}
start();
