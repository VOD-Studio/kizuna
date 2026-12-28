// 授权页面：读取并修改别的网站的机器人在这里的权限。文字一律用 textContent 写入，机器人名字与理由来自对方站点，不可信。
const view = document.getElementById('view');
const toastBox = document.getElementById('toast');
let data = null;
let current = '';
let duration = 'always'; // 新打开的功能给多久。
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
const siteGrant = (bot) => bot.grants.find((g) => !g.room_id) || { functions: [] };
const titleOf = (name) => data.functions.find((f) => f.name === name)?.title || name;
const active = (g) => g.functions.filter((f) => f.active).map((f) => f.name);
const day = (at) => { const d = new Date(at); return (d.getMonth() + 1) + ' 月 ' + d.getDate() + ' 日'; };
const waiting = (bot) => bot.requests.length + bot.calls.filter((c) => c.card).length;

function summary(bot) {
  if (bot.requests.length) return '有新的申请';
  if (waiting(bot)) return '等你确认';
  const n = new Set(bot.grants.flatMap(active)).size;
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

// card 显示一张待答复的卡片，与聊天里看到的是同一个组件。
function card(bot, where, content, path, target) {
  const node = document.createElement('kizuna-card');
  node.setAttribute('wide', '');
  Object.assign(node, {
    card: content, bot: bot.bot, viewer: { user: '', canAnswer: true }, fallback: '这项申请需要更新 Kizuna 后才能答复。',
    resolveUser: (address) => (address === bot.bot ? { name: bot.display_name } : null),
  });
  node.addEventListener('kizuna-answer', (e) => {
    const { action, values } = e.detail;
    e.detail.waitUntil(call('POST', path, { ...target, action, values }).then((next) => {
      data = next;
      toast(action === 'approve' ? '同意了' : '没有同意');
      render();
    }, (err) => {
      if (err.message !== 'login') throw new Error('没有成功：' + err.message);
      showLogin();
    }));
  });
  return el('section', { className: 'ask' }, el('small', {}, where), node);
}

const face = (bot) => el('span', { className: 'face', 'aria-hidden': 'true' }, [...bot.display_name][0] || '?');

function toggle(on, wide, flip, title, ...lines) {
  return el('button', { type: 'button', role: 'switch', 'aria-checked': String(on), className: wide ? 'sw wide' : 'sw', on: flip },
    el('span', {}, el('b', {}, title), ...lines), el('i', { 'aria-hidden': 'true' }));
}

// state 说明一项授权此刻的情况；没有期限时不提期限。
function state(item) {
  if (!item) return '';
  if (item.active) return [item.delegated && '已委托来源站站长指挥', item.expires_at && day(item.expires_at) + '到期'].filter(Boolean).join('，');
  return item.expires_at && Date.parse(item.expires_at) <= Date.now() ? '已经到期' : '功能有变化，需要重新同意';
}

function detail(bot) {
  const g = siteGrant(bot);
  const have = active(g);
  const all = data.functions.length > 0 && have.length === data.functions.length;
  const put = (functions, done, room) => act('PUT', 'bots', { bot: bot.bot, room, functions, duration }, done);
  const rooms = bot.grants.filter((x) => x.room_id);
  const pending = bot.calls.filter((c) => c.card);
  const past = bot.calls.filter((c) => !c.card);
  const when = new Intl.DateTimeFormat('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  const result = { pending: '等叫它的人确认', answering: '正在处理', done: '', failed: '没有做成', rejected: '没有同意', expired: '过期了，没有做', withdrawn: '不用做了' };
  return el('section', { className: 'detail' },
    ...bot.requests.map((r) => card(bot, '用在' + scope(r), r.card, 'decide', { bot: bot.bot, room: r.room_id || undefined })),
    ...pending.map((c) => card(bot, '在' + scope(c) + '，由 ' + c.asked_by + ' 发起。' +
      (c.card.answerers.site_admin ? '只批准这一次，仍须本人确认' : '你可以代为答复'), c.card, 'calls/decide', { id: c.id })),
    el('h3', {}, bot.display_name + '能在这里做的事'),
    el('div', { className: 'long', role: 'group', 'aria-label': '新打开的给多久' }, el('small', {}, '新打开的给多久'),
      ...[['always', '一直'], ['30d', '30 天'], ['7d', '7 天']].map(([id, text]) => el('button', {
        type: 'button', 'aria-pressed': String(id === duration), on: () => { duration = id; render(); },
      }, text))),
    !data.functions.length && el('p', { className: 'none' }, '本站当前没有开放可申请的功能。'),
    data.functions.length > 0 && toggle(all, true, () => put(all ? [] : data.functions.map((f) => f.name), all ? '都收回了' : '全部允许了'), '全部允许',
      el('small', {}, '以后新增的功能不包括在内')),
    el('ul', { className: 'fns' }, ...data.functions.map((f) => {
      const on = have.includes(f.name);
      const next = on ? have.filter((x) => x !== f.name) : [...have, f.name];
      const note = state(g.functions.find((x) => x.name === f.name));
      return el('li', {}, toggle(on, false, () => put(next, (on ? '收回了“' : '允许了“') + f.title + '”'), f.title,
        f.description && el('small', {}, f.description), f.risk !== 'write' && el('small', { className: 'first' }, '每次先问叫它的人'),
        note && el('small', { className: 'first' }, note)));
    })),
    rooms.length > 0 && el('h3', {}, '只在这些聊天室里'),
    rooms.length > 0 && el('ul', { className: 'rooms' }, ...rooms.map((x) => el('li', {},
      el('span', {}, el('b', {}, x.room_name || x.room_id),
        el('small', {}, x.functions.map((f) => titleOf(f.name) + (state(f) && '（' + state(f) + '）')).join('、'))),
      el('button', { type: 'button', className: 'go', on: () => put([], '收回了', x.room_id) }, '收回')))),
    el('h3', {}, '最近做过的事'),
    past.length
      ? el('ul', { className: 'log' }, ...past.map((u) => el('li', {},
        el('time', { dateTime: u.at }, when.format(new Date(u.at))),
        el('span', {}, u.title || titleOf(u.function), (result[u.status] || u.note) && el('small', {}, [result[u.status], u.note].filter(Boolean).join('：'))),
        el('em', {}, u.asked_by.split('@')[0] + ' 让它做的'))))
      : el('p', { className: 'none' }, '还没有做过什么'));
}

function render() {
  const bots = data.items;
  if (!bots.length) {
    view.replaceChildren(el('p', { className: 'empty none' }, '还没有机器人申请过权限。别的网站的机器人进到你的聊天室后，可以向你申请权限；申请会出现在这里，同意之前它什么也做不了。'));
    return;
  }
  const bot = bots.find((b) => b.bot === current) || bots[0];
  current = bot.bot;
  // 重画后把焦点放回同一个控件，键盘操作不会中断。
  const index = [...view.querySelectorAll('button')].indexOf(document.activeElement);
  const scrolled = view.querySelector('.bots')?.scrollLeft || 0;
  view.replaceChildren(el('div', { className: 'cols' },
    el('section', { className: 'bots', 'aria-label': '机器人' }, ...bots.map((b) => el('button', {
      type: 'button', className: 'bot', 'aria-pressed': String(b === bot), on: () => { current = b.bot; render(); },
    }, face(b), el('span', {}, el('b', {}, b.display_name), el('small', {}, summary(b) + '，' + b.server)),
    waiting(b) > 0 && el('span', { className: 'dot', role: 'img', 'aria-label': '等你答复' })))),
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
