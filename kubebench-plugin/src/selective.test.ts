import { describe, expect, it } from 'vitest'
import { parseBandwidth } from './forms'
import type { KboObject } from './kbo'
import {
  MAX_OBJECTS,
  MAX_PATH_LENGTH,
  MAX_PATHS,
  objectText,
  parseObjectLine,
  parseObjects,
  parsePaths,
  restorableClaims,
  selectiveRestoreFromForm,
  validClaimName,
  validVolumePath,
} from './selective'

describe('parseObjectLine', () => {
  it('a namespaced object with a group', () => {
    expect(parseObjectLine('Deployment.apps shop/web')).toEqual({ group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'web' })
  })

  it('a namespaced object without a group', () => {
    expect(parseObjectLine('ConfigMap shop/settings')).toEqual({ kind: 'ConfigMap', namespace: 'shop', name: 'settings' })
  })

  it('a cluster-scoped object', () => {
    expect(parseObjectLine('Namespace shop')).toEqual({ kind: 'Namespace', name: 'shop' })
  })

  it('a group with dots and a name with a colon', () => {
    expect(parseObjectLine('ClusterRole.rbac.authorization.k8s.io system:aggregate')).toEqual({
      group: 'rbac.authorization.k8s.io',
      kind: 'ClusterRole',
      name: 'system:aggregate',
    })
  })

  it('the core group by name', () => {
    expect(parseObjectLine('Secret.core shop/tls')).toEqual({ group: 'core', kind: 'Secret', namespace: 'shop', name: 'tls' })
  })

  it('spaces around and between the parts', () => {
    expect(parseObjectLine('  Service \t shop/web  ')).toEqual({ kind: 'Service', namespace: 'shop', name: 'web' })
  })

  it('a kind in lowercase', () => {
    expect(parseObjectLine('deployment shop/web')).toEqual({ kind: 'deployment', namespace: 'shop', name: 'web' })
  })

  it.each([
    ['only a kind', 'Deployment'],
    ['three parts', 'Deployment shop web'],
    ['a kind with a dash', 'Config-Map shop/x'],
    ['a kind starting with a digit', '1Thing shop/x'],
    ['a kind of 64 characters', `${'K'.repeat(64)} shop/x`],
    ['an empty group', 'Deployment. shop/web'],
    ['a group in uppercase', 'Deployment.Apps shop/web'],
    ['a group ending with a dot', 'Deployment.apps. shop/web'],
    ['an empty namespace', 'ConfigMap /settings'],
    ['an invalid namespace', 'ConfigMap Shop/settings'],
    ['a name with a slash', 'ConfigMap shop/a/b'],
    ['an empty name', 'ConfigMap shop/'],
    ['the name "."', 'Namespace .'],
    ['the name ".."', 'ConfigMap shop/..'],
    ['a name of 254 characters', `ConfigMap shop/${'n'.repeat(254)}`],
  ])('refuses %s', (_, line) => {
    expect(parseObjectLine(line)).toBeUndefined()
  })

  it('a name of 253 characters', () => {
    expect(parseObjectLine(`ConfigMap shop/${'n'.repeat(253)}`)?.name).toHaveLength(253)
  })
})

describe('objectText', () => {
  it('reads back as the line it came from', () => {
    for (const line of ['Deployment.apps shop/web', 'Namespace shop', 'ClusterRole.rbac.authorization.k8s.io system:x']) {
      expect(objectText(parseObjectLine(line)!)).toEqual(line)
    }
  })
})

describe('parseObjects', () => {
  it('an empty text', () => {
    expect(parseObjects('')).toEqual({ values: [], invalid: [], tooMany: false })
  })

  it('valid lines, blank lines and invalid lines with their numbers', () => {
    const parsed = parseObjects('ConfigMap shop/a\n\n  \nnot an object\nNamespace shop\nDeployment shop/')
    expect(parsed.values).toEqual([
      { kind: 'ConfigMap', namespace: 'shop', name: 'a' },
      { kind: 'Namespace', name: 'shop' },
    ])
    expect(parsed.invalid).toEqual([4, 6])
    expect(parsed.tooMany).toBe(false)
  })

  it('an object typed twice, also with the kind in another case', () => {
    expect(parseObjects('ConfigMap shop/a\nconfigmap shop/a\nConfigMap shop/b').values).toEqual([
      { kind: 'ConfigMap', namespace: 'shop', name: 'a' },
      { kind: 'ConfigMap', namespace: 'shop', name: 'b' },
    ])
  })

  it('the same name with another group or namespace counts twice', () => {
    expect(parseObjects('Ingress.networking.k8s.io shop/a\nIngress shop/a\nIngress db/a').values).toHaveLength(3)
  })

  it('more objects than a Restore takes', () => {
    const lines = Array.from({ length: MAX_OBJECTS + 1 }, (_, i) => `ConfigMap shop/c${i}`).join('\n')
    expect(parseObjects(lines).tooMany).toBe(true)
    const fit = Array.from({ length: MAX_OBJECTS }, (_, i) => `ConfigMap shop/c${i}`).join('\n')
    expect(parseObjects(fit).tooMany).toBe(false)
  })
})

describe('validVolumePath', () => {
  it.each(['a.txt', 'data/db', '/data/db', 'data/db/', '..x', 'x..', '.hidden', 'a b', '*', 'dir/.config', '...'])('accepts %s', (path) => {
    expect(validVolumePath(path)).toBe(true)
  })

  it.each([
    ['an empty path', ''],
    ['the root', '/'],
    ['a parent directory', '../etc/passwd'],
    ['a parent directory inside', 'a/../../b'],
    ['a parent directory at the end', 'a/..'],
    ['the current directory', './a'],
    ['the current directory alone', '.'],
    ['the current directory inside', 'a/./b'],
    ['an empty element', 'a//b'],
    ['two leading slashes', '//a'],
    ['a NUL character', 'a\u0000b'],
    ['a path of 4097 characters', 'p'.repeat(MAX_PATH_LENGTH + 1)],
  ])('refuses %s', (_, path) => {
    expect(validVolumePath(path)).toBe(false)
  })

  it('a path of 4096 characters', () => {
    expect(validVolumePath('p'.repeat(MAX_PATH_LENGTH))).toBe(true)
  })
})

describe('parsePaths', () => {
  it('an empty text', () => {
    expect(parsePaths('\n \n')).toEqual({ values: [], invalid: [], tooMany: false })
  })

  it('trims lines, leaves out blank ones and numbers the invalid ones', () => {
    expect(parsePaths('  data/a.txt  \n\n../x\nconfig/\n/data//b')).toEqual({
      values: ['data/a.txt', 'config/'],
      invalid: [3, 5],
      tooMany: false,
    })
  })

  it('a path typed twice', () => {
    expect(parsePaths('a\nb\na').values).toEqual(['a', 'b'])
  })

  it('more paths than one claim takes', () => {
    expect(parsePaths(Array.from({ length: MAX_PATHS + 1 }, (_, i) => `f${i}`).join('\n')).tooMany).toBe(true)
    expect(parsePaths(Array.from({ length: MAX_PATHS }, (_, i) => `f${i}`).join('\n')).tooMany).toBe(false)
  })
})

describe('validClaimName', () => {
  it.each(['data', 'data-copy', 'data.v2', 'a'])('accepts %s', (name) => {
    expect(validClaimName(name)).toBe(true)
  })

  it.each(['', 'Data', '-data', 'data-', 'data/copy', 'a b', 'd'.repeat(254)])('refuses %s', (name) => {
    expect(validClaimName(name)).toBe(false)
  })
})

describe('restorableClaims', () => {
  const backup = (items: unknown[]): KboObject =>
    ({ metadata: { name: 'b' }, spec: {}, status: { volumes: { items } } }) as KboObject

  it('only the completed copies, sorted by namespace and name', () => {
    expect(
      restorableClaims(
        backup([
          { namespace: 'shop', name: 'logs', phase: 'Completed' },
          { namespace: 'db', name: 'data', phase: 'Completed' },
          { namespace: 'shop', name: 'cache', phase: 'Failed' },
          { namespace: 'shop', name: 'tmp', phase: 'Skipped' },
          { namespace: 'shop', name: 'data', phase: 'Completed' },
          { namespace: 'shop', name: 'new', phase: 'InProgress' },
        ]),
      ),
    ).toEqual([
      { namespace: 'db', name: 'data' },
      { namespace: 'shop', name: 'data' },
      { namespace: 'shop', name: 'logs' },
    ])
  })

  it('a backup without volumes', () => {
    expect(restorableClaims({ metadata: { name: 'b' }, spec: {} })).toEqual([])
  })
})

describe('selectiveRestoreFromForm', () => {
  it('objects, with the volume data of named claims', () => {
    expect(
      selectiveRestoreFromForm({
        mode: 'objects',
        name: 'r',
        backup: 'b',
        objects: [
          { group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'web' },
          { kind: 'Namespace', name: 'shop' },
        ],
        existingResourcePolicy: 'Update',
        restoreClaimData: true,
      }),
    ).toEqual({
      apiVersion: 'kbo.kubebench.io/v1alpha1',
      kind: 'Restore',
      metadata: { name: 'r' },
      spec: {
        backupRef: { name: 'b' },
        manifests: {
          existingResourcePolicy: 'Update',
          includedObjects: [
            { group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'web' },
            { kind: 'Namespace', name: 'shop' },
          ],
        },
        volumes: { enabled: true },
      },
    })
  })

  it('objects without volume data', () => {
    const r = selectiveRestoreFromForm({
      mode: 'objects',
      name: 'r',
      backup: 'b',
      objects: [{ kind: 'ConfigMap', namespace: 'shop', name: 'c' }],
      existingResourcePolicy: 'Skip',
      restoreClaimData: false,
    })
    expect(r.spec.volumes).toEqual({ enabled: false })
    expect(r.spec.manifests).toEqual({ existingResourcePolicy: 'Skip', includedObjects: [{ kind: 'ConfigMap', namespace: 'shop', name: 'c' }] })
  })

  it('paths of a claim into the claim itself', () => {
    expect(
      selectiveRestoreFromForm({
        mode: 'files',
        name: 'r',
        backup: 'b',
        claim: { namespace: 'shop', name: 'data' },
        paths: ['a.txt', 'dir/'],
        targetClaim: '',
        targetPath: '',
        overwrite: true,
      }).spec,
    ).toEqual({
      backupRef: { name: 'b' },
      manifests: { enabled: false },
      volumes: { enabled: true, overwrite: true, items: [{ namespace: 'shop', claim: 'data', paths: ['a.txt', 'dir/'] }] },
    })
  })

  it('the whole volume into a directory of another claim', () => {
    expect(
      selectiveRestoreFromForm({
        mode: 'files',
        name: 'r',
        backup: 'b',
        claim: { namespace: 'shop', name: 'data' },
        paths: [],
        targetClaim: 'compare',
        targetPath: 'restored/today',
        overwrite: false,
      }).spec.volumes,
    ).toEqual({
      enabled: true,
      overwrite: false,
      items: [{ namespace: 'shop', claim: 'data', targetClaim: 'compare', targetPath: 'restored/today' }],
    })
  })

  it('a target claim that is the claim itself is left out', () => {
    const volumes = selectiveRestoreFromForm({
      mode: 'files',
      name: 'r',
      backup: 'b',
      claim: { namespace: 'shop', name: 'data' },
      paths: ['a'],
      targetClaim: 'data',
      targetPath: '',
      overwrite: false,
    }).spec.volumes as { items: Record<string, unknown>[] }
    expect(volumes.items[0]).toEqual({ namespace: 'shop', claim: 'data', paths: ['a'] })
  })
})

describe('a bandwidth in a selective restore', () => {
  const objects = {
    mode: 'objects' as const,
    name: 'r',
    backup: 'b',
    objects: [{ kind: 'ConfigMap', namespace: 'shop', name: 'c' }],
    existingResourcePolicy: 'Skip' as const,
    restoreClaimData: true,
  }
  const files = {
    mode: 'files' as const,
    name: 'r',
    backup: 'b',
    claim: { namespace: 'shop', name: 'data' },
    paths: ['a.txt'],
    targetClaim: 'compare',
    targetPath: 'restored',
    overwrite: false,
  }

  it('objects: the run is limited, the selection is unchanged', () => {
    const spec = selectiveRestoreFromForm({ ...objects, bandwidth: parseBandwidth(' 20Mi ') }).spec
    expect(spec.bandwidth).toBe('20Mi')
    expect(spec).toEqual({ ...selectiveRestoreFromForm(objects).spec, bandwidth: '20Mi' })
  })

  it('paths into another claim: the run is limited, the item is unchanged', () => {
    const spec = selectiveRestoreFromForm({ ...files, bandwidth: parseBandwidth('64Ki') }).spec
    expect(spec.bandwidth).toBe('64Ki')
    expect(spec).toEqual({ ...selectiveRestoreFromForm(files).spec, bandwidth: '64Ki' })
  })

  it('no bandwidth typed: no limit in either mode', () => {
    for (const form of [objects, files]) {
      expect(selectiveRestoreFromForm({ ...form, bandwidth: parseBandwidth('') }).spec).not.toHaveProperty('bandwidth')
      expect(selectiveRestoreFromForm(form).spec).not.toHaveProperty('bandwidth')
    }
  })
})
