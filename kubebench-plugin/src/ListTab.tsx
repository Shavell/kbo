import type { TabDescriptor, TableColumn } from '@kubebench/sdk'
import { useState } from 'react'
import {
  API_VERSION,
  applyObject,
  deleteObject,
  generatedName,
  type KboObject,
  type Kind,
  listObjects,
  openYaml,
  PLUGIN_ID,
  topic,
} from './kbo'

/** A pending confirmation: what is asked and what runs on yes. */
interface Pending {
  title: string
  message: string
  confirm: string
  danger: boolean
  run: () => Promise<void>
}

function age(timestamp?: string): string {
  return timestamp ? new Date(timestamp).toLocaleString(document.documentElement.lang) : '—'
}

function phase(value?: string) {
  const { ui } = window.KubeBench
  return value ? <ui.Badge>{value}</ui.Badge> : '—'
}

/** The columns of a kind, as the kind's printer columns show them. */
function columnsOf(kind: Kind, t: (key: string) => string): TableColumn<KboObject>[] {
  const name: TableColumn<KboObject> = {
    key: 'name',
    header: t('columns.name'),
    render: (o) => o.metadata.name,
    sortValue: (o) => o.metadata.name,
  }
  const created: TableColumn<KboObject> = {
    key: 'created',
    header: t('columns.created'),
    render: (o) => age(o.metadata.creationTimestamp),
    sortValue: (o) => o.metadata.creationTimestamp ?? '',
  }
  const message: TableColumn<KboObject> = { key: 'message', header: t('columns.message'), render: (o) => o.status?.message ?? '' }
  switch (kind) {
    case 'BackupStorage':
      return [
        name,
        { key: 'type', header: t('columns.type'), render: (o) => o.status?.type ?? '—' },
        { key: 'target', header: t('columns.target'), render: (o) => o.status?.target ?? '—' },
        { key: 'phase', header: t('columns.phase'), render: (o) => phase(o.status?.phase) },
        { key: 'backups', header: t('columns.backups'), render: (o) => o.status?.backups ?? 0 },
        message,
      ]
    case 'Backup':
      return [
        name,
        { key: 'storage', header: t('columns.storage'), render: (o) => o.spec.storageRef?.name ?? '—' },
        { key: 'phase', header: t('columns.phase'), render: (o) => phase(o.status?.phase) },
        { key: 'size', header: t('columns.size'), render: (o) => o.status?.size ?? '—' },
        { key: 'etcd', header: t('columns.etcd'), render: (o) => phase(o.status?.etcd?.phase) },
        { key: 'manifests', header: t('columns.manifests'), render: (o) => phase(o.status?.manifests?.phase) },
        {
          key: 'volumes',
          header: t('columns.volumes'),
          render: (o) => {
            const v = o.status?.volumes
            return v?.total ? `${v.completed ?? 0}/${v.total}` : phase(v?.phase)
          },
        },
        { ...created, header: t('columns.started'), render: (o) => age(o.status?.startTime ?? o.metadata.creationTimestamp) },
        message,
      ]
    case 'BackupSchedule':
      return [
        name,
        { key: 'schedule', header: t('columns.schedule'), render: (o) => String(o.spec.schedule ?? '') },
        { key: 'suspend', header: t('columns.suspended'), render: (o) => (o.spec.suspend ? t('yes') : t('no')) },
        { key: 'last', header: t('columns.lastBackup'), render: (o) => o.status?.lastBackup ?? '—' },
        { key: 'lastPhase', header: t('columns.phase'), render: (o) => phase(o.status?.lastBackupPhase) },
        { key: 'next', header: t('columns.next'), render: (o) => age(o.status?.nextScheduleTime) },
      ]
    case 'Restore':
      return [
        name,
        { key: 'backup', header: t('columns.backup'), render: (o) => o.spec.backupRef?.name ?? '—' },
        { key: 'phase', header: t('columns.phase'), render: (o) => phase(o.status?.phase) },
        created,
        message,
      ]
  }
}

/** Lists the objects of one of kbo's kinds, with the actions it allows. */
export function ListTab({ tab }: { tab: TabDescriptor }) {
  const kind = (tab.props?.kind as Kind | undefined) ?? 'Backup'
  const { data, i18n, permissions, ui } = window.KubeBench
  const t = i18n.useTranslation(PLUGIN_ID)
  const perms = permissions.usePermissions()
  const canWrite = perms.canWrite && !perms.readOnly
  const query = data.usePluginQuery(() => listObjects(kind), [kind], { topics: [topic(kind)] })
  const [pending, setPending] = useState<Pending | null>(null)

  if (query.errorCode === 'not_found') {
    return <ui.EmptyState icon="archive" title={t('notInstalled.title')} hint={t('notInstalled.hint')} />
  }
  if (query.error) return <ui.EmptyState icon="error" title={t('list.failed')} hint={query.error} />
  if (!query.data) return <ui.EmptyState icon="loading" title={t('list.loading')} />

  const rows = [...query.data.items].sort((a, b) =>
    (b.metadata.creationTimestamp ?? '').localeCompare(a.metadata.creationTimestamp ?? ''),
  )
  const ask = (p: Pending) => setPending(p)
  const action = (label: string, onClick: () => void, disabledReason?: string) => (
    <button
      type="button"
      className="kb-button kb-button--secondary"
      disabled={!canWrite || Boolean(disabledReason)}
      title={!canWrite ? t('actions.noWrite') : disabledReason}
      onClick={(event) => {
        event.stopPropagation()
        onClick()
      }}
    >
      {label}
    </button>
  )

  const actions: TableColumn<KboObject> = {
    key: 'actions',
    header: '',
    render: (o) => {
      const name = o.metadata.name
      switch (kind) {
        case 'BackupStorage':
          return action(
            t('actions.backupNow'),
            () =>
              ask({
                title: t('confirm.backupTitle'),
                message: t('confirm.backupMessage', { storage: name }),
                confirm: t('actions.backupNow'),
                danger: false,
                run: () =>
                  applyObject({
                    apiVersion: API_VERSION,
                    kind: 'Backup',
                    metadata: { name: generatedName(name) },
                    spec: { storageRef: { name } },
                  }),
              }),
            o.status?.phase === 'Ready' ? undefined : t('actions.notReady'),
          )
        case 'Backup':
          return (
            <span style={{ display: 'inline-flex', gap: 6 }}>
              {action(
                t('actions.restore'),
                () =>
                  ask({
                    title: t('confirm.restoreTitle'),
                    message: t('confirm.restoreMessage', { backup: name }),
                    confirm: t('actions.restore'),
                    danger: true,
                    run: () =>
                      applyObject({
                        apiVersion: API_VERSION,
                        kind: 'Restore',
                        metadata: { name: generatedName(name) },
                        spec: { backupRef: { name } },
                      }),
                  }),
                o.status?.phase === 'Completed' || o.status?.phase === 'PartiallyFailed' ? undefined : t('actions.notRestorable'),
              )}
              {action(t('actions.delete'), () =>
                ask({
                  title: t('confirm.deleteTitle'),
                  message: t('confirm.deleteBackup', { backup: name }),
                  confirm: t('actions.delete'),
                  danger: true,
                  run: () => deleteObject('Backup', name),
                }),
              )}
            </span>
          )
        case 'BackupSchedule': {
          const suspend = !o.spec.suspend
          return action(suspend ? t('actions.suspend') : t('actions.resume'), () =>
            ask({
              title: suspend ? t('confirm.suspendTitle') : t('confirm.resumeTitle'),
              message: t(suspend ? 'confirm.suspendMessage' : 'confirm.resumeMessage', { schedule: name }),
              confirm: suspend ? t('actions.suspend') : t('actions.resume'),
              danger: false,
              run: () =>
                applyObject({
                  apiVersion: API_VERSION,
                  kind: 'BackupSchedule',
                  metadata: { name },
                  spec: { ...o.spec, suspend },
                }),
            }),
          )
        }
        case 'Restore':
          return action(t('actions.delete'), () =>
            ask({
              title: t('confirm.deleteTitle'),
              message: t('confirm.deleteRestore', { restore: name }),
              confirm: t('actions.delete'),
              danger: true,
              run: () => deleteObject('Restore', name),
            }),
          )
      }
    },
  }

  return (
    <div style={{ height: '100%', display: 'flex', flexDirection: 'column' }}>
      <ui.Toolbar title={t(`list.title.${kind}`, { count: rows.length })}>
        <button type="button" className="kb-button kb-button--secondary" onClick={data.refreshData}>
          {t('list.refresh')}
        </button>
      </ui.Toolbar>
      <div style={{ flex: 1, minHeight: 0, overflow: 'auto' }}>
        {rows.length === 0 ? (
          <ui.EmptyState icon="archive" title={t(`list.empty.${kind}`)} hint={t('list.emptyHint')} />
        ) : (
          <ui.Table
            columns={[...columnsOf(kind, t), actions]}
            rows={rows}
            rowKey={(o) => o.metadata.name}
            onRowClick={(o) => openYaml(kind, o.metadata.name)}
          />
        )}
      </div>
      <ui.ConfirmDialog
        open={pending !== null}
        title={pending?.title ?? ''}
        message={pending?.message ?? ''}
        confirmLabel={pending?.confirm}
        danger={pending?.danger}
        onClose={() => setPending(null)}
        onConfirm={async () => {
          if (!pending) return
          try {
            await pending.run()
            ui.notify.success(t('done'))
            setPending(null)
          } catch (error) {
            ui.notify.error(error)
            throw error
          }
        }}
      />
    </div>
  )
}
