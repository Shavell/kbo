/**
 * The logic of the plugin's forms, without React: reading what users type,
 * checking it, and turning it into kbo objects.
 */
import { API_VERSION, type KboObject } from './kbo'

/** A name for an object made from the UI: a base, a UTC timestamp and nothing else. */
export function generatedName(base: string, now: Date = new Date()): string {
  const stamp = now.toISOString().replace(/[-:T]/g, '').slice(0, 14)
  return `${base.slice(0, 63 - 15)}-${stamp}`
}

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
  /** Bytes per second of all the backup's agents together, as a quantity ("50Mi"); empty for no limit. */
  bandwidth?: string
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
  if (form.bandwidth) spec.bandwidth = form.bandwidth
  return { apiVersion: API_VERSION, kind: 'Backup', metadata: { name: form.name }, spec }
}

/** Multipliers of the suffixes of a quantity of bytes. */
const QUANTITY_SUFFIXES: Record<string, number> = {
  '': 1,
  k: 1e3,
  M: 1e6,
  G: 1e9,
  T: 1e12,
  Ki: 2 ** 10,
  Mi: 2 ** 20,
  Gi: 2 ** 30,
  Ti: 2 ** 40,
}

/** The smallest bandwidth of a Backup or Restore, in bytes per second. */
export const MIN_BANDWIDTH = 64 * 1024

/**
 * Reads a bandwidth typed as a quantity of bytes per second ("50Mi",
 * "100M", "1048576"): '' when nothing is typed, undefined when it is not
 * such a quantity of at least 64Ki, as the CRDs require.
 */
export function parseBandwidth(text: string): string | undefined {
  const value = text.trim()
  if (value === '') return ''
  const match = /^(\d+(?:\.\d+)?)(k|M|G|T|Ki|Mi|Gi|Ti)?$/.exec(value)
  if (!match) return undefined
  return Number(match[1]) * QUANTITY_SUFFIXES[match[2] ?? ''] >= MIN_BANDWIDTH ? value : undefined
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
  /** Bytes per second of all the restore's agents together, as a quantity ("50Mi"); empty for no limit. */
  bandwidth?: string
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
      ...(form.bandwidth ? { bandwidth: form.bandwidth } : {}),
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

/**
 * Whether a new backup takes a datastore snapshot unless the user says
 * otherwise. A datastore snapshot always holds the whole cluster: it is
 * left out of a backup of some namespaces or of an application.
 */
export function datastoreByDefault(namespaces: string[], application: boolean): boolean {
  return namespaces.length === 0 && !application
}

/**
 * The hours a backup is kept, from the number typed in days or hours: 0
 * when nothing is typed, undefined when it is not a whole number of at
 * least 0.
 */
export function ttlHours(text: string, unit: 'h' | 'd'): number | undefined {
  const value = text.trim() === '' ? 0 : Number(text)
  if (!Number.isInteger(value) || value < 0) return undefined
  return value * (unit === 'd' ? 24 : 1)
}

/** A namespace of the backup and the namespace to restore it into. */
export interface NamespacePair {
  from: string
  to: string
}

/** What is wrong with one row of a namespace mapping. */
export type MappingProblem = 'invalid' | 'duplicate'

/**
 * The problem of each row of a namespace mapping: an empty row has none, a
 * row with a name that is not a namespace name is invalid, and a row that
 * maps a namespace an earlier row maps is a duplicate.
 */
export function mappingProblems(rows: NamespacePair[]): (MappingProblem | undefined)[] {
  return rows.map((row, index) => {
    if (!row.from && !row.to) return undefined
    if (!validNamespace(row.from) || !validNamespace(row.to)) return 'invalid'
    if (rows.findIndex((other) => other.from === row.from) !== index) return 'duplicate'
    return undefined
  })
}
