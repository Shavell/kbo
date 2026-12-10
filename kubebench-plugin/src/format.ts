/**
 * Sizes and times for people, in the page's language. The language (and
 * for times the time zone) are arguments, so that the functions are pure;
 * by default they are the page's.
 */

/** The language of the page, as KubeBench sets it. */
function pageLocale(): string | undefined {
  return document.documentElement.lang || undefined
}

/** A size in bytes for people: 1.5 MiB. */
export function formatBytes(bytes?: number, locale: string | undefined = pageLocale()): string {
  if (bytes === undefined || bytes === null) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  const digits = unit === 0 || value >= 100 ? 0 : 1
  return `${value.toLocaleString(locale, { maximumFractionDigits: digits })} ${units[unit]}`
}

/** A point in time for people, or a dash when there is none. */
export function formatTime(timestamp?: string, locale: string | undefined = pageLocale(), timeZone?: string): string {
  return timestamp ? new Date(timestamp).toLocaleString(locale, timeZone ? { timeZone } : undefined) : '—'
}
