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
/** Tab kind of the details of one Backup. */
export const BACKUP_TAB = `${PLUGIN_ID}.backup`

export interface Condition {
  type: string
  status: string
  reason?: string
  message?: string
  lastTransitionTime?: string
}

/** The result of one volume of a Backup. */
/** One hook of a pod (status.volumes.hooks[].preBackup or postBackup). */
export interface HookStatus {
  phase?: string
  message?: string
  exitCode?: number
}

/** The hooks of one pod that uses a backed-up claim. */
export interface PodHooksStatus {
  namespace: string
  pod: string
  claims?: string[]
  preBackup?: HookStatus
  postBackup?: HookStatus
}

export interface VolumeStatus {
  namespace: string
  name: string
  phase?: string
  message?: string
  /** How the volume is read: Snapshot or Live. */
  method?: string
  node?: string
  files?: number
  bytes?: number
  storedBytes?: number
  warnings?: number
  /** Full or Incremental; unset for copies of kbo versions without file indexes. */
  type?: string
  /** The Backup an incremental copy is based on. */
  parent?: string
  /** The copy's place in its chain: 0 for a full copy. */
  depth?: number
  /** File contents an incremental copy did not store again. */
  bytesSaved?: number
  /** Restore: the claim in the backup, when it was restored into another claim. */
  sourceClaim?: string
  /** Restore of some paths: entries left as they were because they exist. */
  skippedFiles?: number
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
    readOnly?: boolean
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
    encrypted?: boolean
    backups?: number
    warnings?: number
    startTime?: string
    completionTime?: string
    expiresAt?: string
    lastBackup?: string
    lastBackupPhase?: string
    nextScheduleTime?: string
    cluster?: { kubernetesVersion?: string }
    etcd?: { phase?: string; message?: string; datastore?: string; version?: string; node?: string; snapshotBytes?: number; storedBytes?: number }
    manifests?: {
      phase?: string
      message?: string
      objects?: number
      namespaces?: number
      resourceTypes?: number
      storedBytes?: number
      warnings?: number
    }
    volumes?: {
      phase?: string
      message?: string
      total?: number
      completed?: number
      failed?: number
      skipped?: number
      storedBytes?: number
      items?: VolumeStatus[]
      hooks?: PodHooksStatus[]
    }
    conditions?: Condition[]
  }
}

export interface KboList {
  items: KboObject[]
}

/** Lists every object of a kind through KubeBench's read-only Kubernetes API. */
export function listObjects(kind: Kind): Promise<KboList> {
  return window.KubeBench.api.k8sGet<KboList>(`/apis/${API_VERSION}/${KINDS[kind]}`)
}

/** Reads one object of a kind. */
export function getObject(kind: Kind, name: string): Promise<KboObject> {
  return window.KubeBench.api.k8sGet<KboObject>(`/apis/${API_VERSION}/${KINDS[kind]}/${encodeURIComponent(name)}`)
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

// ---------------------------------------------------------------- tabs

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

/** Opens (or focuses) the details of a Backup. */
export function openBackup(name: string): void {
  window.KubeBench.layout.openTab({
    id: `${BACKUP_TAB}.${name}`,
    title: name,
    icon: 'archive',
    kind: BACKUP_TAB,
    props: { name },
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
