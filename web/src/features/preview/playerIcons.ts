/**
 * SVG strings for ArtPlayer's control bar, drawn on the same 24px grid and 2px
 * stroke as lucide.
 */
const svg = (body: string) =>
  `<svg viewBox="0 0 24 24" width="24" height="24" style="fill:none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${body}</svg>`;

const solid = (body: string, size = 24) =>
  `<svg viewBox="0 0 24 24" width="${size}" height="${size}" style="fill:currentColor" aria-hidden="true">${body}</svg>`;

const ten =
  '<text x="12" y="15.4" text-anchor="middle" font-size="8" font-weight="700" style="fill:currentColor" stroke="none">10</text>';

const playPath = '<path d="M7 4.5v15a1 1 0 0 0 1.5.86l12.2-7.5a1 1 0 0 0 0-1.72L8.5 3.64A1 1 0 0 0 7 4.5z"/>';

export const PLAYER_ICONS = {
  back: svg(`<path d="M4 12a8 8 0 1 0 2.6-5.9"/><path d="M7.5 2.5 6 6.4l4 1"/>${ten}`),
  forward: svg(`<path d="M20 12a8 8 0 1 1-2.6-5.9"/><path d="m16.5 2.5 1.5 3.9-4 1"/>${ten}`),
  subtitles: svg('<rect x="2.5" y="5" width="19" height="14" rx="3"/><path d="M6.5 11h4M13.5 11h4M6.5 15h7M16.5 15h1"/>'),
  next: svg('<path d="M5 5v14l10-7z"/><path d="M19 5v14"/>'),
  previous: svg('<path d="M19 5v14L9 12z"/><path d="M5 5v14"/>'),
  play: solid(playPath),
  pause: solid('<rect x="5.5" y="4" width="4.5" height="16" rx="1"/><rect x="14" y="4" width="4.5" height="16" rx="1"/>'),
  volume: svg('<path d="M11 5 6 9H3v6h3l5 4z" style="fill:currentColor"/><path d="M15.5 8.5a5 5 0 0 1 0 7M18.5 5.5a9 9 0 0 1 0 13"/>'),
  volumeClose: svg('<path d="M11 5 6 9H3v6h3l5 4z" style="fill:currentColor"/><path d="m16 9 6 6M22 9l-6 6"/>'),
  setting: svg('<path d="M4 7h9M19 7h1M4 17h1M11 17h9"/><circle cx="16" cy="7" r="2.5"/><circle cx="8" cy="17" r="2.5"/>'),
  pip: svg('<rect x="2.5" y="4.5" width="19" height="15" rx="2.5"/><rect x="12" y="11.5" width="7" height="5.5" rx="1" style="fill:currentColor" stroke="none"/>'),
  fullscreenOn: svg('<path d="M4 9V5.5A1.5 1.5 0 0 1 5.5 4H9M15 4h3.5A1.5 1.5 0 0 1 20 5.5V9M20 15v3.5a1.5 1.5 0 0 1-1.5 1.5H15M9 20H5.5A1.5 1.5 0 0 1 4 18.5V15"/>'),
  fullscreenOff: svg('<path d="M9 4v3.5A1.5 1.5 0 0 1 7.5 9H4M20 9h-3.5A1.5 1.5 0 0 1 15 7.5V4M15 20v-3.5a1.5 1.5 0 0 1 1.5-1.5H20M4 15h3.5A1.5 1.5 0 0 1 9 16.5V20"/>'),
  state: solid(playPath, 38),
  loading: '<span class="tgd-spinner"></span>',
};

export function escapeHtml(text: string): string {
  return text.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
}

/** A real button, so the control is focusable and announced; ArtPlayer's own wrapper is a bare div. */
export function controlButton(label: string, icon: string): string {
  return `<button type="button" class="tgd-ctl" aria-label="${escapeHtml(label)}">${icon}</button>`;
}
