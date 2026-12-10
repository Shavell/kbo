import { beforeAll, describe, expect, it } from 'vitest'
import { formatBytes, formatTime } from './format'

// The first number and date formatting of a process loads its ICU data
// (about 10 ms); paid here, so no test pays it whatever the order.
beforeAll(() => {
  formatBytes(0, 'en')
  formatTime('2026-12-10T00:00:00Z', 'de', 'UTC')
})

describe('formatBytes', () => {
  it('no size', () => {
    expect(formatBytes(undefined, 'en')).toEqual('—')
  })

  it('zero', () => {
    expect(formatBytes(0, 'en')).toEqual('0 B')
  })

  it('a negative size', () => {
    expect(formatBytes(-5, 'en')).toEqual('-5 B')
  })

  it('one byte below a kibibyte', () => {
    expect(formatBytes(1023, 'en')).toEqual('1,023 B')
  })

  it('exactly a kibibyte', () => {
    expect(formatBytes(1024, 'en')).toEqual('1 KiB')
  })

  it('one and a half kibibytes', () => {
    expect(formatBytes(1536, 'en')).toEqual('1.5 KiB')
  })

  it('a size rounded to one decimal', () => {
    expect(formatBytes(1290, 'en')).toEqual('1.3 KiB')
  })

  it('a size just below a hundred of its unit', () => {
    expect(formatBytes(104_794_685, 'en')).toEqual('99.9 MiB')
  })

  it('a size of more than a hundred of its unit', () => {
    expect(formatBytes(157_705_830, 'en')).toEqual('150 MiB')
  })

  it('a size beyond the largest unit', () => {
    expect(formatBytes(1024 ** 6, 'en')).toEqual('1,024 PiB')
  })

  it('a size in German', () => {
    expect(formatBytes(1536, 'de')).toEqual('1,5 KiB')
  })

  it('a size in Turkish', () => {
    expect(formatBytes(1536, 'tr')).toEqual('1,5 KiB')
  })
})

describe('formatTime', () => {
  it('no time', () => {
    expect(formatTime(undefined, 'de', 'UTC')).toEqual('—')
  })

  it('a time in German, in UTC', () => {
    expect(formatTime('2026-12-10T09:05:07Z', 'de', 'UTC')).toEqual('10.12.2026, 09:05:07')
  })

  it('a time in Turkish, in UTC', () => {
    expect(formatTime('2026-12-10T09:05:07Z', 'tr', 'UTC')).toEqual('10.12.2026 09:05:07')
  })

  it('a time in another time zone', () => {
    expect(formatTime('2026-12-10T09:05:07Z', 'de', 'Europe/Istanbul')).toEqual('10.12.2026, 12:05:07')
  })
})
