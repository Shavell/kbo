/**
 * Reading kbo objects for the plugin's lists and details, without React:
 * which objects can be used for what, in which order, and the text of
 * their parts. Texts come from a translation function and a size
 * formatter passed in, so that the functions stay pure.
 */
import type { KboObject, PodHooksStatus, VolumeStatus } from './kbo'

/** Translates a key of the plugin's namespace, with interpolation options. */
export type Translate = (key: string, options?: Record<string, unknown>) => string

/** Whether a Backup in this phase can be restored. */
export function restorable(phase?: string): boolean {
  return phase === 'Completed' || phase === 'PartiallyFailed'
}

/** Objects ordered by creation, the newest first; objects without a time go last. */
export function newestFirst(items: KboObject[]): KboObject[] {
  return [...items].sort((a, b) => (b.metadata.creationTimestamp ?? '').localeCompare(a.metadata.creationTimestamp ?? ''))
}

/** Why a storage cannot receive a backup now, or undefined when it can. */
export function storageBlock(storage: KboObject): 'readOnly' | 'notReady' | undefined {
  if (storage.spec.readOnly) return 'readOnly'
  if (storage.status?.phase !== 'Ready') return 'notReady'
  return undefined
}

/** "completed/total" of a backup's volumes, or undefined before they are counted. */
export function volumesProgress(volumes?: { total?: number; completed?: number }): string | undefined {
  return volumes?.total ? `${volumes.completed ?? 0}/${volumes.total}` : undefined
}

export interface PartRow {
  key: string
  part: string
  phase?: string
  details: string
  stored?: number
  message?: string
}

/** The parts of a backup as rows: datastore, manifests, volumes. */
export function partsOf(b: KboObject, t: Translate, bytes: (count?: number) => string): PartRow[] {
  const rows: PartRow[] = []
  const { etcd, manifests, volumes } = b.status ?? {}
  if (etcd) {
    rows.push({
      key: 'datastore',
      part: t('details.datastore'),
      phase: etcd.phase,
      details: etcd.datastore
        ? t('details.datastoreDetails', {
            datastore: [etcd.datastore, etcd.version].filter(Boolean).join(' '),
            size: bytes(etcd.snapshotBytes),
          })
        : '',
      stored: etcd.storedBytes,
      message: etcd.message,
    })
  }
  if (manifests) {
    rows.push({
      key: 'manifests',
      part: t('details.manifests'),
      phase: manifests.phase,
      details:
        manifests.objects !== undefined
          ? t('details.manifestsDetails', {
              objects: manifests.objects ?? 0,
              namespaces: manifests.namespaces ?? 0,
              types: manifests.resourceTypes ?? 0,
            })
          : '',
      stored: manifests.storedBytes,
      message: manifests.message,
    })
  }
  if (volumes) {
    rows.push({
      key: 'volumes',
      part: t('details.volumes'),
      phase: volumes.phase,
      details: volumes.total
        ? t('details.volumesDetails', { completed: volumes.completed ?? 0, total: volumes.total, failed: volumes.failed ?? 0 })
        : '',
      stored: volumes.storedBytes,
      message: volumes.message,
    })
  }
  return rows
}

/** How a volume was copied: in full, or incremental on its parent. */
export function copyText(volume: VolumeStatus, t: Translate, bytes: (count?: number) => string): string {
  return volume.type === 'Incremental'
    ? t('details.incrementalCopy', { parent: volume.parent ?? '—', depth: volume.depth ?? 0, saved: bytes(volume.bytesSaved ?? 0) })
    : volume.type === 'Full'
      ? t('details.fullCopy')
      : '—'
}

/** Sorts volumes by how they were copied: by type, then by depth in the chain. */
export function copySortKey(volume: VolumeStatus): string {
  return `${volume.type ?? ''}/${String(volume.depth ?? 0).padStart(3, '0')}`
}

/** A volume's message and its number of warnings. */
export function volumeMessage(volume: VolumeStatus, t: Translate): string {
  return [volume.message, volume.warnings ? t('details.warnings', { count: volume.warnings }) : ''].filter(Boolean).join(' · ')
}

/** The messages of a pod's pre-backup and post-backup hooks. */
export function hookMessage(hooks: PodHooksStatus): string {
  return [hooks.preBackup?.message, hooks.postBackup?.message].filter(Boolean).join(' · ')
}
