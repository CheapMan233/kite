/**
 * 自然排序：数字段按数值比较，而不是按字符串比较。
 * 例如 192.168.173.8 < 192.168.173.11 < 192.168.173.86（字符串排序会把 .11 排到 .8 前面）。
 */
export function naturalCompare(a: string, b: string): number {
  const re = /(\d+)|(\D+)/g
  const ax = String(a ?? '').match(re) || []
  const bx = String(b ?? '').match(re) || []
  const len = Math.min(ax.length, bx.length)
  for (let i = 0; i < len; i++) {
    const x = ax[i]
    const y = bx[i]
    const xn = /^\d+$/.test(x)
    const yn = /^\d+$/.test(y)
    if (xn && yn) {
      const d = Number(x) - Number(y)
      if (d !== 0) return d
      continue
    }
    if (x !== y) return x < y ? -1 : 1
  }
  return ax.length - bx.length
}

export function naturalSortBy<T>(items: T[], key: (item: T) => string): T[] {
  return [...items].sort((a, b) => naturalCompare(key(a), key(b)))
}
