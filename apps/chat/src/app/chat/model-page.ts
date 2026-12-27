import { TRANSLATIONS, type Locale, type TranslationKey } from '../i18n/locales';

// The standalone viewer ships as a shared HTML bundle. Keep the WebGL library
// untouched and translate only the viewer's controls and quoted UI messages.
const controls: TranslationKey[] = [
  'model.interactive', 'model.loading', 'model.mesh', 'model.light', 'model.studio',
  'fileEditor.zoomOut', 'fileEditor.zoomIn', 'model.export', 'model.picture',
  'model.gif', 'model.video', 'model.duration', 'common.cancel',
];

export function modelPage(template: string, locale: Locale): string {
  const page = template.replace('__FIBE_MODEL__', '');
  if (locale === 'en') return page;
  const table = TRANSLATIONS[locale];
  const script = page.indexOf('<script>');
  const labels = page.lastIndexOf('"3D preview unavailable"');
  if (script < 0 || labels < script) return page;
  let header = page.slice(0, script).replace('lang="en"', `lang="${locale}"`);
  for (const key of controls) {
    const value = table[key].replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/"/g, '&quot;');
    header = header.split(TRANSLATIONS.en[key]).join(value);
  }

  const quoted = (text: string) => JSON.stringify(text).replace(/</g, '\\u003c');
  let body = page.slice(labels);
  for (const key of ['model.unavailable', 'model.studio', 'model.warm', 'model.rim', 'model.saveFailed'] as const) {
    body = body.replace(quoted(TRANSLATIONS.en[key]), () => quoted(table[key]));
  }
  body = body
    .replace('"Exporting "', () => quoted(table['model.exporting'] + ' '))
    .replace('"Saving\\u2026"', () => quoted(table['common.saving'] + '…'))
    .replace('.toLocaleString()+" triangles"', () =>
      `.toLocaleString(${quoted(locale)})+${quoted(' ' + table['model.triangles'])}`);
  return header + page.slice(script, labels) + body;
}
