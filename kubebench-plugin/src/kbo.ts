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

/** A name for an object made from the UI: a base, a UTC timestamp and nothing else. */
export function generatedName(base: string, now: Date = new Date()): string {
  const stamp = now.toISOString().replace(/[-:T]/g, '').slice(0, 14)
  return `${base.slice(0, 63 - 15)}-${stamp}`
}

/** Whether a Backup in this phase can be restored. */
export function restorable(phase?: string): boolean {
  return phase === 'Completed' || phase === 'PartiallyFailed'
}

/** Whether a part of a backup in this phase holds stored data. */
export function stored(phase?: string): boolean {
  return phase === 'Completed' || phase === 'PartiallyFailed'
}

/** A size in bytes for people: 1.5 MiB. */
export function formatBytes(bytes?: number): string {
  if (bytes === undefined || bytes === null) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  const digits = unit === 0 || value >= 100 ? 0 : 1
  return `${value.toLocaleString(document.documentElement.lang || undefined, { maximumFractionDigits: digits })} ${units[unit]}`
}

// ---------------------------------------------------------------- forms

/** A namespace name (a DNS label). */
const NAMESPACE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/
/** A namespace name or a pattern with "*", as kbo's namespace filters take them. */
const NAMESPACE_PATTERN = /^[a-z0-9*]([-a-z0-9*]*[a-z0-9*])?$/

/** Splits a list of namespaces typed with commas, spaces or new lines. */
export function splitNamespaces(text: string): string[] {
  return [...new Set(text.split(/[\s,]+/).filter(Boolean))]
}

/** The entries of a namespace list that are not names or "*" patterns. */
export function invalidNamespaces(namespaces: string[], patterns: boolean): string[] {
  const valid = patterns ? NAMESPACE_PATTERN : NAMESPACE
  return namespaces.filter((ns) => ns.length > 63 || !valid.test(ns))
}

/** The kinds of applications a backup can be limited to. */
export const APPLICATION_KINDS = ['Deployment', 'StatefulSet', 'DaemonSet', 'CronJob', 'Job', 'HelmRelease'] as const
export type ApplicationKind = (typeof APPLICATION_KINDS)[number]

/** One application: a workload, or with kind HelmRelease a Helm release. */
export interface ApplicationRef {
  kind: ApplicationKind
  namespace: string
  name: string
}

/**
 * Reads "namespace/name" for an application; undefined when it is not a
 * valid namespace and name (a release name has at most 53 characters).
 */
export function parseApplication(kind: ApplicationKind, text: string): ApplicationRef | undefined {
  const [namespace, name, ...rest] = text.trim().split('/')
  const max = kind === 'HelmRelease' ? 53 : 253
  if (rest.length || !namespace || !name || !validNamespace(namespace) || name.length > max) return undefined
  if (!/^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/.test(name)) return undefined
  return { kind, namespace, name }
}

/** The entry of spec.applications for an application. */
export function applicationSpec(app: ApplicationRef): Record<string, unknown> {
  return app.kind === 'HelmRelease'
    ? { helmRelease: { namespace: app.namespace, name: app.name } }
    : { kind: app.kind, namespace: app.namespace, name: app.name }
}

/** What the "New backup" form asks for. */
export interface BackupForm {
  name: string
  storage: string
  namespaces: string[]
  datastore: boolean
  manifests: boolean
  volumes: boolean
  /** Hours to keep the backup; 0 or less keeps it until it is deleted. */
  ttlHours: number
  /** Limits the backup to one application and what it needs. */
  application?: ApplicationRef
}

/** The Backup object a form describes. */
export function backupFromForm(form: BackupForm): KboObject {
  const spec: KboObject['spec'] = {
    storageRef: { name: form.storage },
    etcd: { enabled: form.datastore },
    manifests: { enabled: form.manifests, ...(form.namespaces.length ? { includedNamespaces: form.namespaces } : {}) },
    volumes: { enabled: form.volumes, ...(form.namespaces.length ? { includedNamespaces: form.namespaces } : {}) },
  }
  if (form.application) spec.applications = [applicationSpec(form.application)]
  // Spelled as the operator encodes durations, so that the stored spec
  // equals what the operator reads back.
  if (form.ttlHours > 0) spec.ttl = `${form.ttlHours}h0m0s`
  return { apiVersion: API_VERSION, kind: 'Backup', metadata: { name: form.name }, spec }
}

/** What the "New restore" form asks for. */
export interface RestoreForm {
  name: string
  backup: string
  namespaces: string[]
  /** Pairs of a namespace in the backup and the namespace to restore it into. */
  mapping: { from: string; to: string }[]
  existingResourcePolicy: 'Skip' | 'Update'
  volumes: boolean
}

/** The Restore object a form describes. */
export function restoreFromForm(form: RestoreForm): KboObject {
  const mapping = Object.fromEntries(form.mapping.filter((m) => m.from && m.to).map((m) => [m.from, m.to]))
  return {
    apiVersion: API_VERSION,
    kind: 'Restore',
    metadata: { name: form.name },
    spec: {
      backupRef: { name: form.backup },
      ...(form.namespaces.length ? { includedNamespaces: form.namespaces } : {}),
      ...(Object.keys(mapping).length ? { namespaceMapping: mapping } : {}),
      manifests: { existingResourcePolicy: form.existingResourcePolicy },
      volumes: { enabled: form.volumes },
    },
  }
}

/**
 * Whether a name can name a Backup or Restore: a DNS subdomain of at most
 * 63 characters, as the CRDs' rules require.
 */
export function validName(name: string): boolean {
  return name.length > 0 && name.length <= 63 && /^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/.test(name)
}

/** Whether a namespace name is valid. */
export function validNamespace(name: string): boolean {
  return name.length <= 63 && NAMESPACE.test(name)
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
