/**
 * kbo plugin for KubeBench. Built as an IIFE (see vite.config.ts); when
 * KubeBench loads the script it registers an activity bar entry, a side bar
 * with kbo's four kinds, a list tab for each and commands. It reads through
 * KubeBench's read-only Kubernetes API and changes objects through its
 * apply and delete routes, so every change is checked against the user's
 * role and audited by KubeBench.
 */
import type { PluginManifest } from '@kubebench/sdk'
import { BackupTab } from './BackupTab'
import { BACKUP_TAB, type Kind, KINDS, LIST_TAB, openList, PLUGIN_ID, PLUGIN_VERSION } from './kbo'
import { ListTab } from './ListTab'

// Every locales/<code>.json is one language (bundled at build time).
const locales: Record<string, object> = Object.fromEntries(
  Object.entries(import.meta.glob<object>('./locales/*.json', { eager: true, import: 'default' })).map(
    ([path, bundle]) => [path.replace(/^.*\/(.+)\.json$/, '$1'), bundle],
  ),
)

/** The side bar: one entry per kind. */
function Sidebar() {
  const t = window.KubeBench.i18n.useTranslation(PLUGIN_ID)
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 6, padding: '8px 12px' }}>
      <p style={{ margin: '0 0 6px', fontSize: 12, lineHeight: 1.5, color: 'var(--vscode-descriptionForeground)' }}>
        {t('sidebar.intro')}
      </p>
      {(Object.keys(KINDS) as Kind[]).map((kind) => (
        <button
          key={kind}
          type="button"
          className="kb-button kb-button--secondary"
          style={{ justifyContent: 'flex-start' }}
          onClick={() => openList(kind)}
        >
          {t(`kinds.${kind}`)}
        </button>
      ))}
    </div>
  )
}

const manifest: PluginManifest = {
  id: PLUGIN_ID,
  name: 'manifest.name',
  version: PLUGIN_VERSION,
  description: 'manifest.description',
  category: 'storage',
  locales,
  activityBar: { icon: 'archive', tooltip: 'manifest.tooltip', order: 60 },
  sidebar: { id: `${PLUGIN_ID}.sidebar`, title: 'manifest.name', component: Sidebar },
  tabRenderers: [
    { kind: LIST_TAB, component: ListTab },
    { kind: BACKUP_TAB, component: BackupTab },
  ],
  commands: (Object.keys(KINDS) as Kind[]).map((kind) => ({
    id: `${PLUGIN_ID}.show${kind}`,
    title: `commands.show${kind}`,
    icon: 'archive',
    run: () => openList(kind),
  })),
}

window.KubeBench.registerPlugin(manifest)
