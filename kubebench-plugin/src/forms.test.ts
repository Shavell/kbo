import { describe, expect, it } from 'vitest'
import {
  applicationSpec,
  backupFromForm,
  datastoreByDefault,
  generatedName,
  invalidNamespaces,
  mappingProblems,
  parseApplication,
  parseBandwidth,
  restoreFromForm,
  splitNamespaces,
  ttlHours,
  validName,
  validNamespace,
} from './forms'

describe('generatedName', () => {
  it('a short base', () => {
    const now = new Date('2026-12-10T09:05:07.123Z')
    expect(generatedName('backup', now)).toEqual('backup-20261210090507')
  })

  it('a base of 48 characters', () => {
    const now = new Date('2026-12-10T09:05:07.123Z')
    expect(generatedName('b'.repeat(48), now)).toEqual(`${'b'.repeat(48)}-20261210090507`)
  })

  it('a base of 49 characters', () => {
    const now = new Date('2026-12-10T09:05:07.123Z')
    expect(generatedName('b'.repeat(49), now)).toEqual(`${'b'.repeat(48)}-20261210090507`)
  })
})

describe('splitNamespaces', () => {
  it('an empty text', () => {
    expect(splitNamespaces('')).toEqual([])
  })

  it('names separated by commas', () => {
    expect(splitNamespaces('shop,db')).toEqual(['shop', 'db'])
  })

  it('names separated by spaces, tabs and new lines', () => {
    expect(splitNamespaces('shop db\nweb\tcache')).toEqual(['shop', 'db', 'web', 'cache'])
  })

  it('commas with spaces around them and a trailing comma', () => {
    expect(splitNamespaces(' shop , db ,')).toEqual(['shop', 'db'])
  })

  it('a name typed twice', () => {
    expect(splitNamespaces('shop db shop')).toEqual(['shop', 'db'])
  })
})

describe('invalidNamespaces', () => {
  it('an empty list', () => {
    expect(invalidNamespaces([], false)).toEqual([])
  })

  it('valid names', () => {
    expect(invalidNamespaces(['default', 'kube-system'], false)).toEqual([])
  })

  it('a name with capitals', () => {
    expect(invalidNamespaces(['Shop'], false)).toEqual(['Shop'])
  })

  it('a name that starts with a hyphen', () => {
    expect(invalidNamespaces(['-shop'], true)).toEqual(['-shop'])
  })

  it('a name outside ASCII', () => {
    expect(invalidNamespaces(['café'], false)).toEqual(['café'])
  })

  it('a pattern where patterns are not allowed', () => {
    expect(invalidNamespaces(['team-*'], false)).toEqual(['team-*'])
  })

  it('a pattern where patterns are allowed', () => {
    expect(invalidNamespaces(['team-*'], true)).toEqual([])
  })

  it('a name of 63 characters', () => {
    expect(invalidNamespaces(['n'.repeat(63)], false)).toEqual([])
  })

  it('a name of 64 characters', () => {
    expect(invalidNamespaces(['n'.repeat(64)], false)).toEqual(['n'.repeat(64)])
  })

  it('a pattern of 64 characters', () => {
    expect(invalidNamespaces([`${'n'.repeat(63)}*`], true)).toEqual([`${'n'.repeat(63)}*`])
  })
})

describe('parseApplication', () => {
  it('a workload', () => {
    expect(parseApplication('Deployment', 'shop/web')).toEqual({ kind: 'Deployment', namespace: 'shop', name: 'web' })
  })

  it('spaces and a new line around it', () => {
    expect(parseApplication('Deployment', '  shop/web \n')).toEqual({ kind: 'Deployment', namespace: 'shop', name: 'web' })
  })

  it('a name with dots', () => {
    expect(parseApplication('StatefulSet', 'db/pg.primary')).toEqual({ kind: 'StatefulSet', namespace: 'db', name: 'pg.primary' })
  })

  it('no slash', () => {
    expect(parseApplication('Deployment', 'web')).toEqual(undefined)
  })

  it('a third segment', () => {
    expect(parseApplication('Deployment', 'shop/web/extra')).toEqual(undefined)
  })

  it('an empty namespace', () => {
    expect(parseApplication('Deployment', '/web')).toEqual(undefined)
  })

  it('an empty name', () => {
    expect(parseApplication('Deployment', 'shop/')).toEqual(undefined)
  })

  it('a namespace that is not a namespace name', () => {
    expect(parseApplication('Deployment', 'Shop/web')).toEqual(undefined)
  })

  it('a name with capitals', () => {
    expect(parseApplication('Deployment', 'shop/Web')).toEqual(undefined)
  })

  it('a name that ends in a hyphen', () => {
    expect(parseApplication('Deployment', 'shop/web-')).toEqual(undefined)
  })

  it('a release name of 53 characters', () => {
    const name = 'r'.repeat(53)
    expect(parseApplication('HelmRelease', `shop/${name}`)).toEqual({ kind: 'HelmRelease', namespace: 'shop', name })
  })

  it('a release name of 54 characters', () => {
    expect(parseApplication('HelmRelease', `shop/${'r'.repeat(54)}`)).toEqual(undefined)
  })

  it('a workload name of 253 characters', () => {
    const name = 'j'.repeat(253)
    expect(parseApplication('Job', `batch/${name}`)).toEqual({ kind: 'Job', namespace: 'batch', name })
  })

  it('a workload name of 254 characters', () => {
    expect(parseApplication('Job', `batch/${'j'.repeat(254)}`)).toEqual(undefined)
  })
})

describe('applicationSpec', () => {
  it('a workload', () => {
    expect(applicationSpec({ kind: 'CronJob', namespace: 'batch', name: 'report' })).toEqual({
      kind: 'CronJob',
      namespace: 'batch',
      name: 'report',
    })
  })

  it('a Helm release', () => {
    expect(applicationSpec({ kind: 'HelmRelease', namespace: 'shop', name: 'shop' })).toEqual({
      helmRelease: { namespace: 'shop', name: 'shop' },
    })
  })
})

describe('backupFromForm', () => {
  it('the whole cluster, kept until it is deleted', () => {
    const form = { name: 'nightly', storage: 's3', namespaces: [], datastore: true, manifests: true, volumes: true, ttlHours: 0 }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'nightly' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: true },
        manifests: { enabled: true },
        volumes: { enabled: true },
      },
    })
  })

  it('some namespaces', () => {
    const form = { name: 'shop', storage: 's3', namespaces: ['shop', 'db'], datastore: false, manifests: true, volumes: true, ttlHours: 0 }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'shop' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: false },
        manifests: { enabled: true, includedNamespaces: ['shop', 'db'] },
        volumes: { enabled: true, includedNamespaces: ['shop', 'db'] },
      },
    })
  })

  it('every part turned off', () => {
    const form = { name: 'none', storage: 's3', namespaces: [], datastore: false, manifests: false, volumes: false, ttlHours: 0 }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'none' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: false },
        manifests: { enabled: false },
        volumes: { enabled: false },
      },
    })
  })

  it('a lifetime of 48 hours', () => {
    const form = { name: 'nightly', storage: 's3', namespaces: [], datastore: true, manifests: true, volumes: true, ttlHours: 48 }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'nightly' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: true },
        manifests: { enabled: true },
        volumes: { enabled: true },
        ttl: '48h0m0s',
      },
    })
  })

  it('a negative lifetime', () => {
    const form = { name: 'nightly', storage: 's3', namespaces: [], datastore: true, manifests: true, volumes: true, ttlHours: -1 }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'nightly' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: true },
        manifests: { enabled: true },
        volumes: { enabled: true },
      },
    })
  })

  it('one application', () => {
    const form = {
      name: 'shop',
      storage: 's3',
      namespaces: [],
      datastore: false,
      manifests: true,
      volumes: true,
      ttlHours: 0,
      application: { kind: 'HelmRelease' as const, namespace: 'shop', name: 'shop' },
    }
    expect(backupFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Backup',
      metadata: { name: 'shop' },
      spec: {
        storageRef: { name: 's3' },
        etcd: { enabled: false },
        manifests: { enabled: true },
        volumes: { enabled: true },
        applications: [{ helmRelease: { namespace: 'shop', name: 'shop' } }],
      },
    })
  })
})

describe('parseBandwidth', () => {
  it.each([
    ['', ''],
    ['  ', ''],
    ['50Mi', '50Mi'],
    [' 100M ', '100M'],
    ['64Ki', '64Ki'],
    ['1.5Gi', '1.5Gi'],
    ['65536', '65536'],
    ['66k', '66k'],
  ])('%j is %j', (text, want) => {
    expect(parseBandwidth(text)).toBe(want)
  })

  it.each(['63Ki', '65535', '64k', '0', '-50Mi', '50 Mi', '50MB', '50mi', 'fast', '1e9'])('%j is refused', (text) => {
    expect(parseBandwidth(text)).toBeUndefined()
  })
})

describe('a bandwidth in the objects', () => {
  it('a backup', () => {
    const form = { name: 'slow', storage: 's3', namespaces: [], datastore: true, manifests: true, volumes: true, ttlHours: 0, bandwidth: '20Mi' }
    expect(backupFromForm(form).spec?.bandwidth).toBe('20Mi')
    expect(backupFromForm({ ...form, bandwidth: '' }).spec).not.toHaveProperty('bandwidth')
  })

  it('a restore', () => {
    const form = { name: 'slow', backup: 'nightly', namespaces: [], mapping: [], existingResourcePolicy: 'Skip' as const, volumes: true, bandwidth: '20Mi' }
    expect(restoreFromForm(form).spec?.bandwidth).toBe('20Mi')
    expect(restoreFromForm({ ...form, bandwidth: '' }).spec).not.toHaveProperty('bandwidth')
  })
})

describe('restoreFromForm', () => {
  it('the whole backup', () => {
    const form = { name: 'again', backup: 'nightly', namespaces: [], mapping: [], existingResourcePolicy: 'Skip' as const, volumes: true }
    expect(restoreFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Restore',
      metadata: { name: 'again' },
      spec: {
        backupRef: { name: 'nightly' },
        manifests: { existingResourcePolicy: 'Skip' },
        volumes: { enabled: true },
      },
    })
  })

  it('one namespace into another, updating what exists, without volume data', () => {
    const form = {
      name: 'copy',
      backup: 'nightly',
      namespaces: ['shop'],
      mapping: [{ from: 'shop', to: 'shop-copy' }],
      existingResourcePolicy: 'Update' as const,
      volumes: false,
    }
    expect(restoreFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Restore',
      metadata: { name: 'copy' },
      spec: {
        backupRef: { name: 'nightly' },
        includedNamespaces: ['shop'],
        namespaceMapping: { shop: 'shop-copy' },
        manifests: { existingResourcePolicy: 'Update' },
        volumes: { enabled: false },
      },
    })
  })

  it('mapping rows with an empty side', () => {
    const form = {
      name: 'again',
      backup: 'nightly',
      namespaces: [],
      mapping: [
        { from: 'shop', to: '' },
        { from: '', to: 'db' },
      ],
      existingResourcePolicy: 'Skip' as const,
      volumes: true,
    }
    expect(restoreFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Restore',
      metadata: { name: 'again' },
      spec: {
        backupRef: { name: 'nightly' },
        manifests: { existingResourcePolicy: 'Skip' },
        volumes: { enabled: true },
      },
    })
  })

  it('two rows for one namespace', () => {
    const form = {
      name: 'copy',
      backup: 'nightly',
      namespaces: [],
      mapping: [
        { from: 'shop', to: 'shop-a' },
        { from: 'shop', to: 'shop-b' },
      ],
      existingResourcePolicy: 'Skip' as const,
      volumes: true,
    }
    expect(restoreFromForm(form)).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Restore',
      metadata: { name: 'copy' },
      spec: {
        backupRef: { name: 'nightly' },
        namespaceMapping: { shop: 'shop-b' },
        manifests: { existingResourcePolicy: 'Skip' },
        volumes: { enabled: true },
      },
    })
  })
})

describe('validName', () => {
  it('a plain name', () => {
    expect(validName('nightly')).toEqual(true)
  })

  it('an empty name', () => {
    expect(validName('')).toEqual(false)
  })

  it('a name with dots inside', () => {
    expect(validName('nightly.shop')).toEqual(true)
  })

  it('a name that starts with a dot', () => {
    expect(validName('.nightly')).toEqual(false)
  })

  it('a name with capitals', () => {
    expect(validName('Nightly')).toEqual(false)
  })

  it('a name outside ASCII', () => {
    expect(validName('gece-yedeği')).toEqual(false)
  })

  it('a name of 63 characters', () => {
    expect(validName('n'.repeat(63))).toEqual(true)
  })

  it('a name of 64 characters', () => {
    expect(validName('n'.repeat(64))).toEqual(false)
  })
})

describe('validNamespace', () => {
  it('a plain name', () => {
    expect(validNamespace('kube-system')).toEqual(true)
  })

  it('an empty name', () => {
    expect(validNamespace('')).toEqual(false)
  })

  it('a name with a dot', () => {
    expect(validNamespace('shop.prod')).toEqual(false)
  })

  it('a name of 63 characters', () => {
    expect(validNamespace('n'.repeat(63))).toEqual(true)
  })

  it('a name of 64 characters', () => {
    expect(validNamespace('n'.repeat(64))).toEqual(false)
  })
})

describe('datastoreByDefault', () => {
  it('the whole cluster', () => {
    expect(datastoreByDefault([], false)).toEqual(true)
  })

  it('some namespaces', () => {
    expect(datastoreByDefault(['shop'], false)).toEqual(false)
  })

  it('an application', () => {
    expect(datastoreByDefault([], true)).toEqual(false)
  })
})

describe('ttlHours', () => {
  it('nothing typed', () => {
    expect(ttlHours('', 'd')).toEqual(0)
  })

  it('only spaces', () => {
    expect(ttlHours('   ', 'h')).toEqual(0)
  })

  it('zero days', () => {
    expect(ttlHours('0', 'd')).toEqual(0)
  })

  it('a number of hours', () => {
    expect(ttlHours('5', 'h')).toEqual(5)
  })

  it('a number of days', () => {
    expect(ttlHours('2', 'd')).toEqual(48)
  })

  it('a number with spaces around it', () => {
    expect(ttlHours(' 3 ', 'h')).toEqual(3)
  })

  it('a fraction', () => {
    expect(ttlHours('1.5', 'h')).toEqual(undefined)
  })

  it('a negative number', () => {
    expect(ttlHours('-1', 'd')).toEqual(undefined)
  })

  it('a word', () => {
    expect(ttlHours('two', 'd')).toEqual(undefined)
  })
})

describe('mappingProblems', () => {
  it('no rows', () => {
    expect(mappingProblems([])).toEqual([])
  })

  it('an empty row', () => {
    expect(mappingProblems([{ from: '', to: '' }])).toEqual([undefined])
  })

  it('a valid row', () => {
    expect(mappingProblems([{ from: 'shop', to: 'shop-copy' }])).toEqual([undefined])
  })

  it('a row with one side empty', () => {
    expect(mappingProblems([{ from: 'shop', to: '' }])).toEqual(['invalid'])
  })

  it('a row with a name that is not a namespace name', () => {
    expect(mappingProblems([{ from: 'Shop', to: 'shop-copy' }])).toEqual(['invalid'])
  })

  it('a namespace mapped twice', () => {
    expect(
      mappingProblems([
        { from: 'shop', to: 'shop-a' },
        { from: 'shop', to: 'shop-b' },
      ]),
    ).toEqual([undefined, 'duplicate'])
  })

  it('a namespace mapped twice, the second time to an invalid name', () => {
    expect(
      mappingProblems([
        { from: 'shop', to: 'shop-a' },
        { from: 'shop', to: 'Shop-B' },
      ]),
    ).toEqual([undefined, 'invalid'])
  })
})
