// 纯字符进度条：不使用 emoji，也不使用固定 4 格的方块。
const WIDTH = 24;
const STYLES = [
  {
    name: 'hash',
    bar: (ratio) => {
      const filled = Math.max(0, Math.min(WIDTH, Math.round(WIDTH * ratio)));
      return `[${'#'.repeat(filled)}${'-'.repeat(WIDTH - filled)}] ${Math.round(ratio * 100)}%`;
    },
  },
  {
    name: 'equals',
    bar: (ratio) => {
      const filled = Math.max(0, Math.min(WIDTH, Math.round(WIDTH * ratio)));
      return `[${'='.repeat(filled)}${'.'.repeat(WIDTH - filled)}] ${Math.round(ratio * 100)}%`;
    },
  },
  {
    name: 'plus',
    bar: (ratio) => {
      const filled = Math.max(0, Math.min(WIDTH, Math.round(WIDTH * ratio)));
      return `[${'+'.repeat(filled)}${'-'.repeat(WIDTH - filled)}] ${Math.round(ratio * 100)}%`;
    },
  },
  {
    name: 'spaced',
    bar: (ratio) => {
      const filled = Math.max(0, Math.min(WIDTH, Math.round(WIDTH * ratio)));
      return `[${'#'.repeat(filled)}${' '.repeat(WIDTH - filled)}] ${Math.round(ratio * 100)}%`;
    },
  },
  {
    name: 'dash',
    bar: (ratio) => {
      const filled = Math.max(0, Math.min(WIDTH, Math.round(WIDTH * ratio)));
      return `[${'-'.repeat(filled)}${' '.repeat(WIDTH - filled)}] ${Math.round(ratio * 100)}%`;
    },
  },
];

export function pickProgressStyle() {
  return STYLES[Math.floor(Math.random() * STYLES.length)];
}

export function progressText(style, ratio, label) {
  return `${style.bar(ratio)} ${label}`;
}
