<p align="center">
  <img src="https://raw.githubusercontent.com/VOD-Studio/kizuna/main/docs/assets/icon.svg" width="64" height="64" alt="Kizuna">
</p>
<h1 align="center">@violetjs/kizuna</h1>
<p align="center"><strong>Let people choose what a bot can do, right in the conversation.</strong></p>
<p align="center">
  <a href="https://www.npmjs.com/package/@violetjs/kizuna"><img src="https://img.shields.io/npm/v/%40violetjs%2Fkizuna?color=3e63dd&label=npm" alt="npm version"></a>
  <a href="https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml"><img src="https://github.com/VOD-Studio/kizuna/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/VOD-Studio/kizuna/blob/main/LICENSE"><img src="https://img.shields.io/badge/license-MIT-52617a" alt="MIT license"></a>
</p>
<p align="center"><strong>English</strong> · <a href="https://github.com/VOD-Studio/kizuna/blob/main/packages/kizuna/README.zh-CN.md">简体中文</a></p>

![A light permission card lets a moderator allow pinning but not editing the group. A dark confirmation card asks whether to pin a specific message and notify members.](https://raw.githubusercontent.com/VOD-Studio/kizuna/main/docs/assets/kizuna-cards.png)

`<kizuna-card>` is a native web component for [Kizuna](https://github.com/VOD-Studio/kizuna) chat messages. Use a **grant** card to ask “May I pin messages?” and a **confirm** card to ask “Pin this message for 24 hours?” Your site supplies the message and the signed-in viewer. The element renders the decision and emits DOM events. It makes no API calls to submit answers.

[Try a card](#try-a-card) · [Connect your site](#connect-your-site) · [API](#api) · [Styling](#styling) · [Changelog](https://github.com/VOD-Studio/kizuna/blob/main/packages/kizuna/CHANGELOG.md)

A `confirm` card with `answerers.site_admin` requests one-time approval from the host. Approval does not execute the action: the original speaker must answer a separate confirmation card. Pass each card and its updates through unchanged, including `require_origin_admin` and `delegate.<function>` switches.

## Try a card

```sh
npm install @violetjs/kizuna
```

Paste this into the browser entry point of a project such as Vite. Toggle **Notify members**, then choose **Pin**. The page shows the exact answer without contacting a server. You can change your choice and try again.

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
  title: 'Pin this message?',
  requested_by: user,
  answerers: { users: [user] },
  expires_at: new Date(Date.now() + 30 * 60_000).toISOString(),
  blocks: [
    { type: 'fields', items: [
      { label: 'Message', value: 'Meet at the north gate at 9 AM.' },
      { label: 'Duration', value: '24 hours' },
    ] },
    { type: 'switch', id: 'notify', label: 'Notify members', value: true },
  ],
  actions: [{ id: 'reject', text: 'Cancel' }, { id: 'approve', text: 'Pin' }],
};

card.addEventListener('kizuna-answer', (event) => {
  event.preventDefault(); // Local preview only: keep the card interactive.
  const { action, values } = event.detail;
  output.textContent = JSON.stringify({ action, values }, null, 2);
});
document.body.append(card, output);
```

The card supplies its own titles, field labels and button text. Built-in status messages, deadlines and validation hints are currently in Simplified Chinese.

## Connect your site

For a `kizuna.ext.card.create` message, set `card.bot` to the sender's federated address, `card.fallback` to `message.fallback_text`, and `card.card` to `message.content`. Set `card.viewer` from the signed-in session. Keep the same element when the message is edited and assign the updated content to `card.card`.

Replace the preview listener with a submission handler. Here `cardId` is the **federated ID of the card message**. `/api/chat/card-answers` is an example endpoint **on your site**, not a Kizuna endpoint.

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
        if (!response.ok) throw new Error('Could not submit your answer. Try again.');
      }),
    );
  });
}
```

Call `waitUntil` **synchronously** in the listener. If the promise rejects, the card shows the error and enables the buttons again. Success keeps them disabled until the result arrives in an edited message. Do not call `preventDefault()` in this handler.

Your server must verify the session and permission to answer before writing `kizuna.ext.card.answer` to the outbox. Never take the actor's identity from browser input or expose sidecar credentials. See the [site adapter contract](https://github.com/VOD-Studio/kizuna/blob/main/api/adapter/v1/openapi.yaml).

## API

The package registers `<kizuna-card>` on import in a browser. It ships TypeScript declarations, including `KizunaCard`, `CardState`, `CardViewer` and `CardAnswerDetail`. Pass objects as **DOM properties**, not JSON attributes.

| Property | Purpose |
| --- | --- |
| `card` | Version 1 card content. Use `kind: 'grant'` for permissions or `'confirm'` for one action. |
| `bot` | Federated sender address, e.g. `mori@notes.example`. |
| `viewer` | `{ user, siteAdmin?, canAnswer? }`. Use `null` for a read-only view. This controls presentation, not authorization. |
| `resolveUser` | Optional `(address) => ({ name, avatar, site })` lookup. Return `null` to use the address. |
| `fallback` | Plain text for unsupported card versions or blocks. No action buttons are shown. |
| `answerable` | Read-only. Whether the viewer can answer the current card. |

Use `text` and `fields` for context. `checks`, `choice`, `switch`, `number` and `input` collect values keyed by the block's `id`.

| Event | What the site does |
| --- | --- |
| `kizuna-answer` | Submit `detail.action` (`approve` or `reject`) and optional `detail.values` with the card ID. |
| `kizuna-withdraw` | Ask the server to withdraw a pending request via `POST /local/v1/cards/{card_id}/withdraw`. |
| `kizuna-revoke` | Ask the server to revoke a grant via `POST /local/v1/cards/{card_id}/revoke`. |

All three events bubble across the shadow boundary and expose `detail.waitUntil(promise)`. A rejected answer does not include field values.

### React and Vue

- **React 19:** import the package before rendering. In JSX use `onkizuna-answer={onAnswer}`; the event name includes the hyphen. A ref also works with `addEventListener`.
- **Vue 3:** mark `kizuna-card` as a custom element with `compilerOptions.isCustomElement`. Bind `:card.prop="state"`, `:viewer.prop="viewer"` and `:resolveUser.prop="resolveUser"`, then listen with `@kizuna-answer="onAnswer"`.

## Styling

The element follows `color-scheme` and is at most **380px** wide. Add `wide` to remove the cap or set `theme="light"` or `theme="dark"` to override the inherited scheme.

```css
kizuna-card {
  color-scheme: light dark;
  --kizuna-accent: #3e63dd;
}
```

The component derives readable tones from the accent. Override `--kizuna-paper`, `--kizuna-ink` and `--kizuna-muted` for the surface, body text and secondary text.

**Browser support:** Chrome 123+, Safari 17.5+, Firefox 128+.  
**License:** [MIT](https://github.com/VOD-Studio/kizuna/blob/main/LICENSE).
