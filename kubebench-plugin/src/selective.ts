/**
 * The logic of the "Restore objects or files" form, without React: reading
 * the objects and paths users type, checking them as the Restore's schema
 * does, and turning the form into a Restore.
 *
 * The plugin cannot list what a backup holds: the manifests and the file
 * indexes are in the storage, which only kbo's gateway reads, with a token
 * for one directory. The objects and paths are therefore typed; the claims
 * come from the Backup's status.
 */
import { validNamespace } from './forms'
import { API_VERSION, type KboObject } from './kbo'

/** At most this many objects a Restore names (spec.manifests.includedObjects). */
export const MAX_OBJECTS = 1024
/** At most this many paths of one claim a Restore names (spec.volumes.items[].paths). */
export const MAX_PATHS = 32
/** The longest path the Restore's schema accepts. */
export const MAX_PATH_LENGTH = 4096

/** One object of a backup, as spec.manifests.includedObjects names it. */
export interface ObjectRef {
  /** API group; "core" for the core group, absent for the kind in any group. */
  group?: string
  kind: string
  /** Absent for a cluster-scoped object. */
  namespace?: string
  name: string
}

/** What a multi-line text field yields: the valid entries and the numbers (from 1) of the invalid lines. */
export interface ParsedLines<T> {
  values: T[]
  invalid: number[]
  /** More entries than a Restore takes. */
  tooMany: boolean
}

const KIND = /^[A-Za-z][A-Za-z0-9]*$/
const DNS_SUBDOMAIN = /^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/

/** Whether a name is a DNS subdomain, as claim names are. */
export function validClaimName(name: string): boolean {
  return name.length > 0 && name.length <= 253 && DNS_SUBDOMAIN.test(name)
}

/** Whether an object name can be named: at most 253 characters, no white space or "/", not "." or "..". */
function validObjectName(name: string): boolean {
  return name.length > 0 && name.length <= 253 && !/[\s/]/.test(name) && name !== '.' && name !== '..'
}

/**
 * Reads one object, typed as "Kind[.group] [namespace/]name": for example
 * "Deployment.apps shop/web", "ConfigMap shop/settings", "Namespace shop" or
 * "ClusterRole.rbac.authorization.k8s.io system:aggregate". Undefined when
 * the line is not such an object.
 */
export function parseObjectLine(line: string): ObjectRef | undefined {
  const parts = line.trim().split(/\s+/)
  if (parts.length !== 2) return undefined
  const [kindPart, ref] = parts
  const dot = kindPart.indexOf('.')
  const kind = dot < 0 ? kindPart : kindPart.slice(0, dot)
  const group = dot < 0 ? undefined : kindPart.slice(dot + 1)
  if (kind.length > 63 || !KIND.test(kind)) return undefined
  if (group !== undefined && (group.length > 253 || !DNS_SUBDOMAIN.test(group))) return undefined
  const slash = ref.indexOf('/')
  const namespace = slash < 0 ? undefined : ref.slice(0, slash)
  const name = slash < 0 ? ref : ref.slice(slash + 1)
  if (namespace !== undefined && !(namespace.length > 0 && validNamespace(namespace))) return undefined
  if (!validObjectName(name)) return undefined
  return { ...(group ? { group } : {}), kind, ...(namespace ? { namespace } : {}), name }
}

/** The text of an object, as the form reads it: "Kind[.group] [namespace/]name". */
export function objectText(o: ObjectRef): string {
  return `${o.kind}${o.group ? `.${o.group}` : ''} ${o.namespace ? `${o.namespace}/` : ''}${o.name}`
}

/**
 * Reads the objects typed one per line. Blank lines are left out, an
 * object typed twice counts once (kinds are compared without case, as kbo
 * matches them).
 */
export function parseObjects(text: string): ParsedLines<ObjectRef> {
  const values: ObjectRef[] = []
  const invalid: number[] = []
  const seen = new Set<string>()
  text.split('\n').forEach((line, index) => {
    if (!line.trim()) return
    const o = parseObjectLine(line)
    if (!o) {
      invalid.push(index + 1)
      return
    }
    const key = [o.kind.toLowerCase(), o.group ?? '', o.namespace ?? '', o.name].join('\u0000')
    if (seen.has(key)) return
    seen.add(key)
    values.push(o)
  })
  return { values, invalid, tooMany: values.length > MAX_OBJECTS }
}

/**
 * Whether a path can name an entry of a volume, as the Restore's schema
 * checks it: relative to the volume's root (a leading or trailing "/" is
 * allowed), elements separated by single slashes, none of them ".", ".."
 * or empty, not the root itself, at most 4096 characters.
 */
export function validVolumePath(path: string): boolean {
  if (path.length === 0 || path.length > MAX_PATH_LENGTH || path === '/') return false
  if (path.includes('\u0000') || path.includes('//')) return false
  return !/(^|\/)\.\.?(\/|$)/.test(path)
}

/**
 * Reads the paths typed one per line. Each line is trimmed; blank lines are
 * left out and a path typed twice counts once.
 */
export function parsePaths(text: string): ParsedLines<string> {
  const values: string[] = []
  const invalid: number[] = []
  text.split('\n').forEach((line, index) => {
    const path = line.trim()
    if (!path) return
    if (!validVolumePath(path)) {
      invalid.push(index + 1)
      return
    }
    if (!values.includes(path)) values.push(path)
  })
  return { values, invalid, tooMany: values.length > MAX_PATHS }
}

/** One claim of a backup. */
export interface ClaimRef {
  namespace: string
  name: string
}

/** The claims of a backup whose copy can be restored (Completed), sorted. */
export function restorableClaims(backup: KboObject): ClaimRef[] {
  return (backup.status?.volumes?.items ?? [])
    .filter((v) => v.phase === 'Completed')
    .map((v) => ({ namespace: v.namespace, name: v.name }))
    .sort((a, b) => `${a.namespace}/${a.name}`.localeCompare(`${b.namespace}/${b.name}`))
}

/** What the "Restore objects or files" form asks for when it restores objects. */
export interface ObjectsRestoreForm {
  mode: 'objects'
  name: string
  backup: string
  objects: ObjectRef[]
  existingResourcePolicy: 'Skip' | 'Update'
  /** Also restore the volume data of the claims among the objects. */
  restoreClaimData: boolean
  /** Bytes per second of all the restore's agents together, as a quantity ("50Mi"); empty for no limit. */
  bandwidth?: string
}

/** What the "Restore objects or files" form asks for when it restores files of a volume. */
export interface FilesRestoreForm {
  mode: 'files'
  name: string
  backup: string
  claim: ClaimRef
  /** Paths of the volume; empty restores the whole volume. */
  paths: string[]
  /** Another existing claim of the namespace to restore into; empty for the claim itself. */
  targetClaim: string
  /** A directory of the target claim to restore below; empty for its root. */
  targetPath: string
  /** Replace files that exist; without it they are left as they are. */
  overwrite: boolean
  /** Bytes per second of all the restore's agents together, as a quantity ("50Mi"); empty for no limit. */
  bandwidth?: string
}

export type SelectiveRestoreForm = ObjectsRestoreForm | FilesRestoreForm

/** The Restore object a "Restore objects or files" form describes. */
export function selectiveRestoreFromForm(form: SelectiveRestoreForm): KboObject {
  const base = { apiVersion: API_VERSION, kind: 'Restore', metadata: { name: form.name } }
  if (form.mode === 'objects') {
    return {
      ...base,
      spec: {
        backupRef: { name: form.backup },
        manifests: {
          existingResourcePolicy: form.existingResourcePolicy,
          includedObjects: form.objects.map((o) => ({
            ...(o.group ? { group: o.group } : {}),
            kind: o.kind,
            ...(o.namespace ? { namespace: o.namespace } : {}),
            name: o.name,
          })),
        },
        volumes: { enabled: form.restoreClaimData },
        ...(form.bandwidth ? { bandwidth: form.bandwidth } : {}),
      },
    }
  }
  const targetClaim = form.targetClaim && form.targetClaim !== form.claim.name ? form.targetClaim : ''
  return {
    ...base,
    spec: {
      backupRef: { name: form.backup },
      manifests: { enabled: false },
      volumes: {
        enabled: true,
        overwrite: form.overwrite,
        items: [
          {
            namespace: form.claim.namespace,
            claim: form.claim.name,
            ...(form.paths.length ? { paths: form.paths } : {}),
            ...(targetClaim ? { targetClaim } : {}),
            ...(form.targetPath ? { targetPath: form.targetPath } : {}),
          },
        ],
      },
      ...(form.bandwidth ? { bandwidth: form.bandwidth } : {}),
    },
  }
}
