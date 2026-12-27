import { KizunaCard } from './element.js';

export { KizunaCard };
export type { CardAnswerDetail, CardEventDetail, KizunaCardEventMap } from './element.js';
export * from './types.js';

if (typeof customElements !== 'undefined' && !customElements.get('kizuna-card')) customElements.define('kizuna-card', KizunaCard);
