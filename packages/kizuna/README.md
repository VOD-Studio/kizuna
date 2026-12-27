# @violetjs/kizuna

在任意网站的聊天里显示 [Kizuna](https://github.com/VOD-Studio/kizuna) 卡片：机器人向站长申请权限，或在执行一项功能前请人确认。

`<kizuna-card>` 是标准的网页组件，不依赖框架，React、Vue 与普通网页都能用。它只负责显示和收集答复；身份核对、保存与发送由网站完成。

```bash
npm i @violetjs/kizuna
```

## 用法

```js
import '@violetjs/kizuna';

const card = document.createElement('kizuna-card');
card.card = message.content;        // kizuna.ext.card.create 消息的内容，原样传入
card.fallback = message.fallback_text;
card.bot = message.sender;          // 发送者的联邦地址
card.viewer = { user: 'alice@site-a.example', siteAdmin: false }; // 没有登录时传 null
card.resolveUser = (address) => ({ name: '…', avatar: '…', site: '…' });

card.addEventListener('kizuna-answer', (e) => {
  const { action, values } = e.detail;
  e.detail.waitUntil(postAnswer(message.id, { action, values }));
});
card.addEventListener('kizuna-withdraw', (e) => e.detail.waitUntil(withdraw(message.id)));
card.addEventListener('kizuna-revoke', (e) => e.detail.waitUntil(revoke(message.id)));
```

以上都是属性（property），不是 HTML 属性。任何一项变化都会重新显示；重复传入同一张卡片会保留正在填写的内容。

### React

React 19 会自动按属性传入：

```tsx
<kizuna-card
  card={message.content}
  bot={message.sender}
  viewer={viewer}
  resolveUser={resolveUser}
  onkizuna-answer={(e) => e.detail.waitUntil(answer(e.detail))}
/>
```

### Vue

在编译选项里把 `kizuna-card` 设为自定义元素（`isCustomElement: (tag) => tag === 'kizuna-card'`），然后：

```vue
<kizuna-card :card.prop="message.content" :bot.prop="message.sender" :viewer.prop="viewer"
  :resolveUser.prop="resolveUser" @kizuna-answer="onAnswer" />
```

## 属性与事件

| 属性 | 说明 |
|---|---|
| `card` | 消息内容（`CardState`），答复后由边车更新，其中带 `result` |
| `bot` | 机器人的联邦地址，即消息发送者 |
| `viewer` | `{ user, siteAdmin? }`；决定显示答复者、发起人还是其他成员的界面 |
| `resolveUser` | 按联邦地址返回 `{ name, avatar?, site? }`；没有时显示地址里的名字 |
| `fallback` | 消息的 `fallback_text`；遇到本版本不认识的卡片时只显示这段文字 |
| `answerable` | 只读，当前查看者此刻能否答复 |

| 事件 | 网站要做的事 |
|---|---|
| `kizuna-answer` | 核对登录状态，把 `card_id`、`action`、`values` 写成 `kizuna.ext.card.answer` 发件箱事件 |
| `kizuna-withdraw` | 由后端调用边车的 `POST /local/v1/cards/{card_id}/withdraw` |
| `kizuna-revoke` | 由后端调用边车的 `POST /local/v1/cards/{card_id}/revoke` |

`e.detail.waitUntil(promise)` 期间按钮不能再点。成功后等更新过的 `card` 传入；失败时恢复按钮，并显示 `Error` 的 `message`。

按钮是否出现只是界面提示。持有房间的边车会再核对一次答复者的身份。

## 外观

| CSS 变量 | 说明 |
|---|---|
| `--kizuna-accent` | 网站的颜色，只取色相与饱和度，深浅由组件决定，其余颜色都由它推算 |
| `--kizuna-paper`、`--kizuna-ink`、`--kizuna-muted` | 可选，纸面、文字与次要文字的颜色 |

深浅色跟随所在位置的 `color-scheme`；网站用类名切换主题时，设置 `theme="light"` 或 `theme="dark"`。卡片默认最宽 320 像素，加上 `wide` 属性后占满可用宽度。

需要 Chrome 123、Safari 17.5 或 Firefox 128 以上的浏览器。
