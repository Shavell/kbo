import { beforeAll, describe, expect, it } from 'vitest'
import {
  copySortKey,
  copyText,
  hookMessage,
  newestFirst,
  partsOf,
  restorable,
  storageBlock,
  type Translate,
  volumeMessage,
  volumesProgress,
} from './status'

// The first string comparison of a process sets up its collator (about
// 5 ms); paid here, so no test pays it whatever the order.
beforeAll(() => {
  'b'.localeCompare('a')
})

/** Shows which key a text comes from, with its options. */
const t: Translate = (key, options) => (options ? `${key} ${JSON.stringify(options)}` : key)
/** Shows which size was formatted. */
const bytes = (count?: number) => `${count} bytes`

describe('restorable', () => {
  it('a completed backup', () => {
    expect(restorable('Completed')).toEqual(true)
  })

  it('a partly failed backup', () => {
    expect(restorable('PartiallyFailed')).toEqual(true)
  })

  it('a failed backup', () => {
    expect(restorable('Failed')).toEqual(false)
  })

  it('a running backup', () => {
    expect(restorable('InProgress')).toEqual(false)
  })

  it('a backup without a phase', () => {
    expect(restorable(undefined)).toEqual(false)
  })
})

describe('newestFirst', () => {
  it('no objects', () => {
    expect(newestFirst([])).toEqual([])
  })

  it('objects created at different times', () => {
    const items = [
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
      { metadata: { name: 'new', creationTimestamp: '2026-12-09T00:00:00Z' }, spec: {} },
    ]
    expect(newestFirst(items)).toEqual([
      { metadata: { name: 'new', creationTimestamp: '2026-12-09T00:00:00Z' }, spec: {} },
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
    ])
  })

  it('an object without a creation time', () => {
    const items = [
      { metadata: { name: 'unknown' }, spec: {} },
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
    ]
    expect(newestFirst(items)).toEqual([
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
      { metadata: { name: 'unknown' }, spec: {} },
    ])
  })

  it('the list it was given stays as it was', () => {
    const items = [
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
      { metadata: { name: 'new', creationTimestamp: '2026-12-09T00:00:00Z' }, spec: {} },
    ]
    newestFirst(items)
    expect(items).toEqual([
      { metadata: { name: 'old', creationTimestamp: '2026-12-01T00:00:00Z' }, spec: {} },
      { metadata: { name: 'new', creationTimestamp: '2026-12-09T00:00:00Z' }, spec: {} },
    ])
  })
})

describe('storageBlock', () => {
  it('a ready storage', () => {
    expect(storageBlock({ metadata: { name: 's3' }, spec: {}, status: { phase: 'Ready' } })).toEqual(undefined)
  })

  it('a read-only storage', () => {
    expect(storageBlock({ metadata: { name: 's3' }, spec: { readOnly: true }, status: { phase: 'Ready' } })).toEqual('readOnly')
  })

  it('a storage that is not ready', () => {
    expect(storageBlock({ metadata: { name: 's3' }, spec: {}, status: { phase: 'Unavailable' } })).toEqual('notReady')
  })

  it('a storage without a status', () => {
    expect(storageBlock({ metadata: { name: 's3' }, spec: {} })).toEqual('notReady')
  })

  it('a read-only storage that is not ready', () => {
    expect(storageBlock({ metadata: { name: 's3' }, spec: { readOnly: true }, status: { phase: 'Pending' } })).toEqual('readOnly')
  })
})

describe('volumesProgress', () => {
  it('volumes counted and partly copied', () => {
    expect(volumesProgress({ total: 3, completed: 2 })).toEqual('2/3')
  })

  it('volumes counted, none copied yet', () => {
    expect(volumesProgress({ total: 3 })).toEqual('0/3')
  })

  it('a backup without volumes', () => {
    expect(volumesProgress({ total: 0, completed: 0 })).toEqual(undefined)
  })

  it('volumes not counted yet', () => {
    expect(volumesProgress(undefined)).toEqual(undefined)
  })
})

describe('partsOf', () => {
  it('a backup without a status', () => {
    expect(partsOf({ metadata: { name: 'nightly' }, spec: {} }, t, bytes)).toEqual([])
  })

  it('a datastore part', () => {
    const backup = {
      metadata: { name: 'nightly' },
      spec: {},
      status: {
        etcd: { phase: 'Completed', datastore: 'etcd', version: '3.6.0', snapshotBytes: 2048, storedBytes: 1024, message: 'from node-1' },
      },
    }
    expect(partsOf(backup, t, bytes)).toEqual([
      {
        key: 'datastore',
        part: 'details.datastore',
        phase: 'Completed',
        details: 'details.datastoreDetails {"datastore":"etcd 3.6.0","size":"2048 bytes"}',
        stored: 1024,
        message: 'from node-1',
      },
    ])
  })

  it('a datastore part without a version', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { etcd: { phase: 'Completed', datastore: 'sqlite', snapshotBytes: 512 } } }
    expect(partsOf(backup, t, bytes)).toEqual([
      {
        key: 'datastore',
        part: 'details.datastore',
        phase: 'Completed',
        details: 'details.datastoreDetails {"datastore":"sqlite","size":"512 bytes"}',
      },
    ])
  })

  it('a datastore part not taken yet', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { etcd: { phase: 'Pending' } } }
    expect(partsOf(backup, t, bytes)).toEqual([{ key: 'datastore', part: 'details.datastore', phase: 'Pending', details: '' }])
  })

  it('a manifests part', () => {
    const backup = {
      metadata: { name: 'nightly' },
      spec: {},
      status: { manifests: { phase: 'Completed', objects: 120, namespaces: 5, resourceTypes: 30, storedBytes: 4096 } },
    }
    expect(partsOf(backup, t, bytes)).toEqual([
      {
        key: 'manifests',
        part: 'details.manifests',
        phase: 'Completed',
        details: 'details.manifestsDetails {"objects":120,"namespaces":5,"types":30}',
        stored: 4096,
      },
    ])
  })

  it('a manifests part that stored no objects', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { manifests: { phase: 'Completed', objects: 0 } } }
    expect(partsOf(backup, t, bytes)).toEqual([
      {
        key: 'manifests',
        part: 'details.manifests',
        phase: 'Completed',
        details: 'details.manifestsDetails {"objects":0,"namespaces":0,"types":0}',
      },
    ])
  })

  it('a manifests part not counted yet', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { manifests: { phase: 'InProgress' } } }
    expect(partsOf(backup, t, bytes)).toEqual([{ key: 'manifests', part: 'details.manifests', phase: 'InProgress', details: '' }])
  })

  it('a volumes part', () => {
    const backup = {
      metadata: { name: 'nightly' },
      spec: {},
      status: { volumes: { phase: 'PartiallyFailed', total: 3, completed: 2, failed: 1, storedBytes: 10, message: 'one claim failed' } },
    }
    expect(partsOf(backup, t, bytes)).toEqual([
      {
        key: 'volumes',
        part: 'details.volumes',
        phase: 'PartiallyFailed',
        details: 'details.volumesDetails {"completed":2,"total":3,"failed":1}',
        stored: 10,
        message: 'one claim failed',
      },
    ])
  })

  it('a volumes part with nothing copied or failed yet', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { volumes: { phase: 'InProgress', total: 2 } } }
    expect(partsOf(backup, t, bytes)).toEqual([
      { key: 'volumes', part: 'details.volumes', phase: 'InProgress', details: 'details.volumesDetails {"completed":0,"total":2,"failed":0}' },
    ])
  })

  it('a volumes part without volumes', () => {
    const backup = { metadata: { name: 'nightly' }, spec: {}, status: { volumes: { phase: 'Completed', total: 0 } } }
    expect(partsOf(backup, t, bytes)).toEqual([{ key: 'volumes', part: 'details.volumes', phase: 'Completed', details: '' }])
  })

  it('every part', () => {
    const backup = {
      metadata: { name: 'nightly' },
      spec: {},
      status: {
        volumes: { phase: 'Completed' },
        manifests: { phase: 'Completed' },
        etcd: { phase: 'Skipped' },
      },
    }
    expect(partsOf(backup, t, bytes)).toEqual([
      { key: 'datastore', part: 'details.datastore', phase: 'Skipped', details: '' },
      { key: 'manifests', part: 'details.manifests', phase: 'Completed', details: '' },
      { key: 'volumes', part: 'details.volumes', phase: 'Completed', details: '' },
    ])
  })
})

describe('copyText', () => {
  it('an incremental copy', () => {
    const volume = { namespace: 'shop', name: 'data', type: 'Incremental', parent: 'nightly-1', depth: 2, bytesSaved: 100 }
    expect(copyText(volume, t, bytes)).toEqual('details.incrementalCopy {"parent":"nightly-1","depth":2,"saved":"100 bytes"}')
  })

  it('an incremental copy without parent, depth or savings', () => {
    const volume = { namespace: 'shop', name: 'data', type: 'Incremental' }
    expect(copyText(volume, t, bytes)).toEqual('details.incrementalCopy {"parent":"—","depth":0,"saved":"0 bytes"}')
  })

  it('a full copy', () => {
    expect(copyText({ namespace: 'shop', name: 'data', type: 'Full', depth: 0 }, t, bytes)).toEqual('details.fullCopy')
  })

  it('a copy without a type', () => {
    expect(copyText({ namespace: 'shop', name: 'data' }, t, bytes)).toEqual('—')
  })
})

describe('copySortKey', () => {
  it('a full copy', () => {
    expect(copySortKey({ namespace: 'shop', name: 'data', type: 'Full', depth: 0 })).toEqual('Full/000')
  })

  it('an incremental copy deep in its chain', () => {
    expect(copySortKey({ namespace: 'shop', name: 'data', type: 'Incremental', depth: 12 })).toEqual('Incremental/012')
  })

  it('a copy deeper than three digits', () => {
    expect(copySortKey({ namespace: 'shop', name: 'data', type: 'Incremental', depth: 1000 })).toEqual('Incremental/1000')
  })

  it('a copy without a type or depth', () => {
    expect(copySortKey({ namespace: 'shop', name: 'data' })).toEqual('/000')
  })
})

describe('volumeMessage', () => {
  it('a message and warnings', () => {
    expect(volumeMessage({ namespace: 'shop', name: 'data', message: 'slow disk', warnings: 2 }, t)).toEqual(
      'slow disk · details.warnings {"count":2}',
    )
  })

  it('only a message', () => {
    expect(volumeMessage({ namespace: 'shop', name: 'data', message: 'slow disk' }, t)).toEqual('slow disk')
  })

  it('only warnings', () => {
    expect(volumeMessage({ namespace: 'shop', name: 'data', warnings: 1 }, t)).toEqual('details.warnings {"count":1}')
  })

  it('neither', () => {
    expect(volumeMessage({ namespace: 'shop', name: 'data', warnings: 0 }, t)).toEqual('')
  })
})

describe('hookMessage', () => {
  it('both hooks with a message', () => {
    const hooks = {
      namespace: 'db',
      pod: 'pg-0',
      preBackup: { phase: 'Succeeded', message: 'frozen' },
      postBackup: { phase: 'Succeeded', message: 'thawed' },
    }
    expect(hookMessage(hooks)).toEqual('frozen · thawed')
  })

  it('only the post-backup hook with a message', () => {
    const hooks = { namespace: 'db', pod: 'pg-0', preBackup: { phase: 'Succeeded' }, postBackup: { phase: 'Failed', message: 'exit code 1' } }
    expect(hookMessage(hooks)).toEqual('exit code 1')
  })

  it('no hooks', () => {
    expect(hookMessage({ namespace: 'db', pod: 'pg-0' })).toEqual('')
  })
})
