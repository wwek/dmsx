import { useState } from 'react'
import { api } from '../api'
import type { Database, DdlRun } from '../api'
import { useI18n } from '../i18n'
import { act } from '../lib/format'

type Props = {
  database?: Database
  databases: Database[]
  ddls: DdlRun[]
  refresh: () => Promise<void>
}

export function DdlPage({ database, databases, ddls, refresh }: Props) {
  const { t, when } = useI18n()
  const scope = database ? [database] : databases
  const targets = scope.filter((db) => db.engine === 'mysql' || db.engine === 'mariadb')
  ddls = ddls.filter((row) => !database || row.databaseId === database.id)
  const [ddlLog, setDdlLog] = useState('')
  const [ddlMeta, setDdlMeta] = useState('')
  const [ddlPercent, setDdlPercent] = useState(0)

  const phases: Record<string, string> = {
    queued: t.ddl.phaseQueued,
    checking: t.ddl.phaseChecking,
    instant: t.ddl.phaseInstant,
    copying: t.ddl.phaseCopying,
    awaiting_cutover: t.ddl.phaseAwaiting,
    cutover: t.ddl.phaseCutover,
    done: t.ddl.phaseDone,
    rolled_back: t.ddl.phaseRolledBack,
  }
  const phaseOf = (row: DdlRun) => (row.phase && phases[row.phase]) || ''

  function watch(row: DdlRun) {
    setDdlLog(row.log || '')
    setDdlPercent(row.percent || 0)
    setDdlMeta(
      `${row.tool || 'gh-ost'} · ${row.execute ? t.ddl.cutover : t.ddl.dryRun}` +
        (row.error ? ` · ${row.error}` : row.status ? ` · ${row.status}` : ''),
    )
    if (row.status && row.status !== 'running' && row.status !== 'queued') return
    const socket = new WebSocket(`${location.origin.replace(/^http/, 'ws')}/api/ddl/runs/${row.id}/stream`)
    socket.onmessage = (event) => {
      const message = JSON.parse(event.data)
      if (message.line) setDdlLog((prev) => prev + message.line + '\n')
      if (message.kind === 'progress') {
        setDdlPercent(message.progress?.percent || 0)
        setDdlMeta(
          `${message.progress?.copied || 0} / ${message.progress?.total || '?'} · ETA ${message.progress?.eta || '—'}`,
        )
      }
      if (message.kind === 'phase') {
        setDdlMeta(`${message.phase}${message.message ? ' · ' + message.message : ''}`)
        refresh()
      }
      if (message.kind === 'done') {
        setDdlMeta(message.status + (message.error ? ' · ' + message.error : ''))
        refresh()
      }
    }
  }

  return (
    <div className="split">
      <form
        onSubmit={(event) => {
          event.preventDefault()
          const form = event.currentTarget
          const data = Object.fromEntries(new FormData(form).entries()) as Record<string, string>
          const box = (name: string) => (form.elements.namedItem(name) as HTMLInputElement | null)?.checked || false
          act(async () => {
            const run = await api<{ id: string }>('/api/ddl/runs', {
              method: 'POST',
              body: JSON.stringify({
                databaseId: data.databaseId,
                statement: data.statement,
                tool: data.tool,
                chunkSize: Number(data.chunkSize),
                execute: box('execute'),
                preempt: box('preempt'),
                allowConcurrentTables: box('allowConcurrentTables'),
                skipCutoverChecks: box('skipCutoverChecks'),
                cutoverTimeoutSeconds: Number(data.cutoverTimeoutSeconds || 0),
              }),
            })
            watch({ id: run.id, status: 'queued', tool: data.tool, execute: box('execute') })
            await refresh()
          })
        }}
      >
        <h2>{t.ddl.title}</h2>
        <p className="muted">{t.ddl.mysqlOnly}</p>
        {database ? (
          <input type="hidden" name="databaseId" value={database.id} />
        ) : (
          <label>
            {t.common.database}
            <select name="databaseId" disabled={!targets.length}>
              {targets.map((db) => (
                <option key={db.id} value={db.id}>
                  {db.name}
                </option>
              ))}
            </select>
          </label>
        )}
        <label>
          {t.ddl.statement}
          <textarea name="statement" required defaultValue="ALTER TABLE orders ADD COLUMN note varchar(64)" />
        </label>
        <label>
          {t.ddl.tool}
          <select name="tool">
            <option value="gh-ost">gh-ost</option>
            <option value="pt-osc">pt-online-schema-change</option>
          </select>
        </label>
        <label>
          {t.ddl.chunk}
          <input name="chunkSize" type="number" defaultValue={1000} />
        </label>
        <label>
          {t.ddl.timeout}
          <input name="cutoverTimeoutSeconds" type="number" defaultValue={1800} min={0} step={60} />
        </label>
        <p className="muted">{t.ddl.timeoutHint}</p>
        <label className="check">
          <input name="execute" type="checkbox" />
          <span>{t.ddl.execute}</span>
        </label>
        <label className="check">
          <input name="preempt" type="checkbox" />
          <span>{t.ddl.preempt}</span>
        </label>
        <label className="check">
          <input name="allowConcurrentTables" type="checkbox" />
          <span>{t.ddl.concurrent}</span>
        </label>
        <label className="check">
          <input name="skipCutoverChecks" type="checkbox" />
          <span>{t.ddl.skipChecks}</span>
        </label>
        <button className="primary" type="submit" disabled={!targets.length}>
          {t.ddl.start}
        </button>
      </form>
      <div>
        <article className="card">
          <strong>{t.ddl.shadowHint}</strong>
          <div className="bar" style={{ marginTop: 14 }}>
            <span style={{ width: `${ddlPercent}%` }} />
          </div>
          <p className="muted">{ddlMeta}</p>
          <pre className="log">{ddlLog}</pre>
        </article>
        <div className="list" style={{ marginTop: 12 }}>
          {ddls.map((row) => (
            <article key={row.id}>
              <div className="row">
                <strong>{row.table || t.ddl.change}</strong>
                <span className="tag">{row.status}</span>
                {phaseOf(row) ? <span className="tag">{phaseOf(row)}</span> : null}
              </div>
              <span className="muted">{row.statement}</span>
              <span className="muted">
                {row.tool || 'gh-ost'} · {row.execute ? t.ddl.cutover : t.ddl.dryRun}
                {row.chunkSize ? ` · ${t.ddl.chunk} ${row.chunkSize}` : ''}
                {row.schema ? ` · ${row.schema}.${row.table}` : ''}
              </span>
              <span className="muted">
                {when(row.startedAt)}
                {row.finishedAt ? ` · ${t.ddl.finished} ${when(row.finishedAt)}` : ''}
                {row.status === 'running' || row.percent
                  ? ` · ${Math.round(row.percent || 0)}% · ${row.copied || 0}/${row.total || '?'} · ETA ${row.eta || '—'}`
                  : ''}
              </span>
              {row.waitedFor ? (
                <span className="muted">
                  {t.ddl.waited} {row.waitedFor}
                </span>
              ) : null}
              {row.fastPath?.applied ? (
                <span className="muted">
                  {t.ddl.fastPath} {row.fastPath.algorithm} · {row.fastPath.elapsed}
                </span>
              ) : null}
              {row.ghostTable ? (
                <span className="muted">
                  {t.ddl.ghost} {row.ghostTable}
                </span>
              ) : null}
              {row.oldTable ? (
                <span className="muted">
                  {t.ddl.old} {row.oldTable}
                </span>
              ) : null}
              {row.swapRows ? (
                <span className="muted">
                  {t.ddl.gate} {row.gateRows || 0} → {row.swapRows} · {row.swapChecksum}
                </span>
              ) : null}
              {row.error ? <span className="err">{row.error}</span> : null}
              {row.rollbackError ? <span className="err">{row.rollbackError}</span> : null}
              <div className="actions">
                <button className="ghost" type="button" onClick={() => watch(row)}>
                  {t.ddl.watch}
                </button>
                {row.status === 'running' && row.phase === 'awaiting_cutover' ? (
                  <button
                    className="primary"
                    type="button"
                    onClick={() =>
                      act(async () => {
                        await api(`/api/ddl/runs/${row.id}/cutover`, { method: 'POST' })
                        await refresh()
                      })
                    }
                  >
                    {t.ddl.release}
                  </button>
                ) : null}
                {row.status === 'success' &&
                row.oldTable &&
                row.rollbackStatus !== 'success' &&
                row.rollbackStatus !== 'running' ? (
                  <button
                    className="ghost"
                    type="button"
                    onClick={() =>
                      act(async () => {
                        await api(`/api/ddl/runs/${row.id}/rollback`, { method: 'POST' })
                        await refresh()
                      })
                    }
                  >
                    {t.ddl.rollback}
                  </button>
                ) : null}
                {row.status === 'running' || row.status === 'queued' ? (
                  <button
                    className="ghost"
                    type="button"
                    onClick={() =>
                      act(async () => {
                        await api(`/api/runs/${row.id}/cancel`, { method: 'POST' })
                        await refresh()
                      })
                    }
                  >
                    {t.common.cancel}
                  </button>
                ) : null}
              </div>
            </article>
          ))}
          {!ddls.length ? <p className="muted">{t.ddl.empty}</p> : null}
        </div>
      </div>
    </div>
  )
}
