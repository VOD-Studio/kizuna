<p align="center">
  <img src="https://raw.githubusercontent.com/VOD-Studio/kizuna/main/docs/assets/icon.svg" width="64" height="64" alt="Kizuna">
</p>
<h1 align="center">@violetjs/kizuna</h1>
<p align="center"><strong>机器人能做什么，让用户在对话里决定。</strong></p>
<p align="center">
  <a href="https://www.npmjs.com/package/@violetjs/kizuna"><img src="https://img.shields.io/npm/v/%40violetjs%2Fkizuna?color=3e63dd&label=npm" alt="npm 版本"></a>
  <a href="https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml"><img src="https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/VOD-Studio/kizuna/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-MIT-52617a" alt="MIT 许可"></a>
</p>
<p align="center"><a href="https://github.com/VOD-Studio/kizuna/blob/main/packages/kizuna/README.md">English</a> · <strong>简体中文</strong></p>

![左侧是浅色权限申请卡，群主只勾选了置顶消息；右侧是深色执行确认卡，可以选择置顶时是否通知群成员。](https://raw.githubusercontent.com/VOD-Studio/kizuna/main/docs/assets/kizuna-cards.png)

`<kizuna-card>` 是显示 [Kizuna](https://github.com/VOD-Studio/kizuna) 聊天消息的原生网页组件。「以后可以置顶消息吗？」用**权限申请卡**（`grant`）。「把这条消息置顶 24 小时吗？」用**执行确认卡**（`confirm`）。网站提供消息和当前用户，组件显示卡片，通过 DOM 事件交回答复，不会自行调用接口提交。

[试一张卡片](#试一张卡片) · [接入网站](#接入网站) · [接口](#接口) · [外观](#外观) · [更新日志](https://github.com/VOD-Studio/kizuna/blob/main/packages/kizuna/CHANGELOG.md)

含 `answerers.site_admin` 的 `confirm` 卡片是单次审批。群主或持有方站长批准后，发起人还要在另一张卡上确认。原样传递两张卡及其更新，包括 `require_origin_admin` 和 `delegate.<功能名>` 开关。

## 试一张卡片

```sh
npm install @violetjs/kizuna
```

把这段代码放进 Vite 等项目的浏览器入口。切换「通知群成员」，点击「确认置顶」，页面就会显示本次答复。示例不请求服务器，可以来回切换、重复尝试。

```js
import '@violetjs/kizuna';

const card = document.createElement('kizuna-card');
const output = document.createElement('pre');
const user = 'lin@studio.example';

card.bot = 'mori@notes.example';
card.viewer = { user };
card.card = {
  version: 1,
  kind: 'confirm',
  title: '置顶这条消息？',
  requested_by: user,
  answerers: { users: [user] },
  expires_at: new Date(Date.now() + 30 * 60_000).toISOString(),
  blocks: [
    { type: 'fields', items: [
      { label: '消息', value: '周六早上九点，在北门集合。' },
      { label: '时长', value: '24 小时' },
    ] },
    { type: 'switch', id: 'notify', label: '通知群成员', value: true },
  ],
  actions: [{ id: 'reject', text: '取消' }, { id: 'approve', text: '确认置顶' }],
};

card.addEventListener('kizuna-answer', (event) => {
  event.preventDefault(); // 仅供本地预览，保留可交互状态。
  const { action, values } = event.detail;
  output.textContent = JSON.stringify({ action, values }, null, 2);
});
document.body.append(card, output);
```

标题、字段名和按钮文字都由卡片内容提供。组件内置的状态、有效期和表单校验提示目前使用简体中文。

## 接入网站

收到 `kizuna.ext.card.create` 消息时，把发送者的联邦地址赋给 `card.bot`，把 `message.fallback_text` 赋给 `card.fallback`，把 `message.content` 赋给 `card.card`。根据当前登录会话设置 `card.viewer`。收到消息编辑时，保留原来的元素，给 `card.card` 重新赋值即可。

用下面的提交逻辑**替换**预览示例中的监听器。`cardId` 是**卡片消息的联邦 ID**。`/api/chat/card-answers` 是示例中的**网站自有接口**，不是 Kizuna 的接口。

```js
function connectAnswer(card, cardId) {
  card.addEventListener('kizuna-answer', ({ detail }) => {
    const { action, values } = detail;
    detail.waitUntil(
      fetch('/api/chat/card-answers', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ card_id: cardId, action, values }),
      }).then((response) => {
        if (!response.ok) throw new Error('提交失败，请重试。');
      }),
    );
  });
}
```

在事件监听器里**同步**调用 `waitUntil`。请求失败时，卡片会显示错误并恢复按钮。提交成功后，按钮保持禁用，直到网站收到带有处理结果的消息编辑。这里不要调用 `preventDefault()`。

网站后端必须核实登录身份和答复权限，再向发件箱写入 `kizuna.ext.card.answer`。不要信任浏览器提交的答复者身份，也不要把边车凭据放到前端。消息结构见[网站适配接口](https://github.com/VOD-Studio/kizuna/blob/main/api/adapter/v1/openapi.yaml)。

## 接口

浏览器导入包时会自动注册 `<kizuna-card>`。包内提供 TypeScript 声明，包括 `KizunaCard`、`CardState`、`CardViewer` 和 `CardAnswerDetail`。对象要赋给 **DOM 属性**，不要序列化成 HTML 属性字符串。

| 属性 | 用途 |
| --- | --- |
| `card` | 第 1 版卡片内容。`kind: 'grant'` 申请权限，`'confirm'` 确认一次具体操作。 |
| `bot` | 发送者的联邦地址，例如 `mori@notes.example`。 |
| `viewer` | `{ user, siteAdmin?, canAnswer? }`，设为 `null` 时只读。它决定界面显示，不能代替服务端鉴权。 |
| `resolveUser` | 可选的 `(address) => ({ name, avatar, site })` 查询函数。返回 `null` 时从地址取名。 |
| `fallback` | 遇到不支持的卡片版本或内容块时，只显示这段纯文本，不显示操作按钮。 |
| `answerable` | 只读，表示当前查看者此刻能否答复。 |

`text` 和 `fields` 用来说明操作内容。`checks`、`choice`、`switch`、`number` 和 `input` 用来收集输入，提交时以各内容块的 `id` 为键。

| 事件 | 网站如何处理 |
| --- | --- |
| `kizuna-answer` | 将 `detail.action`（`approve` 或 `reject`）、可选的 `detail.values` 与卡片 ID 一起提交。 |
| `kizuna-withdraw` | 由后端调用 `POST /local/v1/cards/{card_id}/withdraw`，撤回还没有答复的申请。 |
| `kizuna-revoke` | 由后端调用 `POST /local/v1/cards/{card_id}/revoke`，收回已经授予的权限。 |

三个事件都会冒泡、穿过 Shadow DOM 边界，并提供 `detail.waitUntil(promise)`。选择拒绝时不会附带表单值。

### React 和 Vue

- **React 19：** 在渲染前导入组件。JSX 中写 `onkizuna-answer={onAnswer}`，保留事件名中的连字符。也可以通过 ref 调用 `addEventListener`。
- **Vue 3：** 用 `compilerOptions.isCustomElement` 将 `kizuna-card` 标为自定义元素。用 `:card.prop="state"`、`:viewer.prop="viewer"` 和 `:resolveUser.prop="resolveUser"` 绑定属性，用 `@kizuna-answer="onAnswer"` 监听答复。

## 外观

卡片跟随 `color-scheme`，默认最大宽度为 **320px**。添加 `wide` 取消宽度上限，或用 `theme="light"`、`theme="dark"` 单独指定明暗主题。

```css
kizuna-card {
  color-scheme: light dark;
  --kizuna-accent: #3e63dd;
}
```

组件会从主色推算出适合阅读的明暗配色。需要进一步调整时，可以分别用 `--kizuna-paper`、`--kizuna-ink` 和 `--kizuna-muted` 设置卡片底色、正文和辅助文字颜色。

**浏览器支持：** Chrome 123+、Safari 17.5+、Firefox 128+。  
**许可：** [MIT](https://github.com/VOD-Studio/kizuna/blob/main/LICENSE)。
