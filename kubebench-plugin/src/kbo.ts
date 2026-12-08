import manifest from '../plugin.json'

/** The plugin id: also its i18n namespace and the prefix of its tab ids. */
export const PLUGIN_ID = manifest.id
export const PLUGIN_VERSION = manifest.version

/** The API group and version of kbo's kinds. */
export const GROUP = 'kbo.kubebench.io'
export const API_VERSION = `${GROUP}/v1alpha1`

/** The kinds the plugin shows, with their plural resource names. */
export const KINDS = {
  BackupStorage: 'backupstorages',
  Backup: 'backups',
  BackupSchedule: 'backupschedules',
  Restore: 'restores',
} as const
export type Kind = keyof typeof KINDS

/** Tab kind of a list of one of kbo's kinds (tab kinds are global, so prefixed). */
export const LIST_TAB = `${PLUGIN_ID}.list`

export interface Condition {
  type: string
  status: string
  reason?: string
  message?: string
}

/** The parts of a kbo object the plugin reads. */
export interface KboObject {
  apiVersion?: string
  kind?: string
  metadata: { name: string; creationTimestamp?: string; labels?: Record<string, string>; deletionTimestamp?: string }
  spec: Record<string, unknown> & {
    storageRef?: { name: string }
    backupRef?: { name: string }
    schedule?: string
    suspend?: boolean
    s3?: { bucket: string }
    nfs?: { server: string; path: string }
    pvc?: { claimName: string }
  }
  status?: {
    phase?: string
    message?: string
    size?: string
    type?: string
    target?: string
    backups?: number
    startTime?: string
    lastBackup?: string
    lastBackupPhase?: string
    nextScheduleTime?: string
    etcd?: { phase?: string }
    manifests?: { phase?: string }
    volumes?: { phase?: string; total?: number; completed?: number; failed?: number }
    conditions?: Condition[]
  }
}

interface KboList {
  items: KboObject[]
}

/** Lists every object of a kind through KubeBench's read-only Kubernetes API. */
export function listObjects(kind: Kind): Promise<KboList> {
  return window.KubeBench.api.k8sGet<KboList>(`/apis/${API_VERSION}/${KINDS[kind]}`)
}

/** The live-update topic of a kind, so that lists refresh when it changes. */
export function topic(kind: Kind): string {
  return `${KINDS[kind]}.${GROUP}`
}

/** Creates or updates an object through KubeBench's apply route (audited, needs write). */
export async function applyObject(object: KboObject): Promise<void> {
  await window.KubeBench.api.apiFetch('/resource/apply', { method: 'POST', body: JSON.stringify(object) })
  window.KubeBench.data.refreshData()
}

/** Deletes an object. Deleting a Backup deletes its data unless its deletionPolicy is Retain. */
export async function deleteObject(kind: Kind, name: string): Promise<void> {
  await window.KubeBench.api.apiFetch('/resource', {
    method: 'DELETE',
    params: { apiVersion: API_VERSION, kind, name, propagation: 'Background' },
  })
  window.KubeBench.data.refreshData()
}

/** A name for an object made from the UI: a base, a UTC timestamp and nothing else. */
export function generatedName(base: string, now: Date = new Date()): string {
  const stamp = now.toISOString().replace(/[-:T]/g, '').slice(0, 14)
  return `${base.slice(0, 63 - 15)}-${stamp}`
}

/** Opens (or focuses) the list of a kind. */
export function openList(kind: Kind): void {
  const { layout, i18n } = window.KubeBench
  layout.openTab({
    id: `${LIST_TAB}.${kind}`,
    title: i18n.t(`kinds.${kind}`, { ns: PLUGIN_ID }),
    titleKey: `kinds.${kind}`,
    titleNs: PLUGIN_ID,
    icon: 'archive',
    kind: LIST_TAB,
    props: { kind },
  })
}

/** Opens an object as read-only YAML in an editor tab. */
export function openYaml(kind: Kind, name: string): void {
  window.KubeBench.layout.openTab({
    id: `yaml:${API_VERSION}:${kind}:${name}`,
    title: name,
    icon: 'file-code',
    kind: 'yaml',
    props: { ref: { apiVersion: API_VERSION, kind, name } },
  })
}
