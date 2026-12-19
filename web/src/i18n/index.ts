// The one message API (see README.md). Components use `useT()` / `useServerText()`;
// plain code uses `t()` / `serverText()`. Nothing else imports react-intl.
export type { MessageKey } from "@/locales/keys";
export {
  adminMessagesRequested,
  extraMessagesRequestVersion,
  loadAdminEnglishForTests,
  loadAdminTranslations,
  loadExtraEnglishForTests,
  loadExtraTranslations,
  loadTranslations,
  PSEUDO_LOCALES_ENABLED,
  registerLocaleProvider,
  requestAdminMessages,
  requestExtraMessages,
  setAdminLoadError,
  settleExtraLoad,
  subscribeAdminRequest,
  subscribeExtraRequest,
  type Messages,
} from "./catalog";
export {
  appIntl,
  codeNumber,
  createAppIntl,
  englishText,
  ensureExtraMessages,
  exactAmount,
  messageNumberingSystem,
  numberText,
  serverText,
  setAppIntl,
  subscribeAppIntl,
  t,
  type RichValues,
  type TextValues,
} from "./format";
export {
  useAdminMessages,
  useAppLanguage,
  useServerRichText,
  useServerText,
  useT,
  type Translate,
} from "./hooks";
export { lazyWithExtraMessages } from "./lazy";
export { AppIntlProvider } from "./provider";
