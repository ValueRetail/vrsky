// The database source and destination editors, moved out of PropertyEditor
// so they can be tested on their own (#753): rendering PropertyEditor in a
// test counts all of it against the coverage gate. Test Connection goes
// through the management API, which forwards to db-consumer or db-producer.
import { useState } from 'react'
import SecretInput from './SecretInput'
import { StyledInput, StyledSelect } from './StyledFields'
import { testDraftConnection } from './connectorSample'

export function DatabaseConsumerConfig({
  config,
  setConfig,
  deployedConnectionId,
}: {
  config: Record<string, unknown>
  setConfig: (config: Record<string, unknown>) => void
  deployedConnectionId?: string
}) {
  const [testStatus, setTestStatus] = useState<{ ok?: boolean; error?: string; tables?: string[] } | null>(null)
  const [testing, setTesting] = useState(false)

  const dbConfig = (config.database as Record<string, unknown>) || {}
  const host = (dbConfig.host as string) || ''
  const port = (dbConfig.port as number) || 5432
  const user = (dbConfig.user as string) || ''
  const password = (dbConfig.password as string) || ''
  const database = (dbConfig.database as string) || ''
  const table = (dbConfig.table as string) || ''
  const query = (dbConfig.query as string) || ''
  const pollInterval = (dbConfig.poll_interval_seconds as number) || 0

  const updateDB = (updates: Record<string, unknown>) => {
    setConfig({
      ...config,
      database: { ...dbConfig, ...updates },
    })
  }

  // Through the management API, which forwards to db-consumer (#753).
  const testConnection = async () => {
    setTesting(true)
    setTestStatus(null)
    const data = await testDraftConnection({ type: 'database', database: { host, port, user, password, database, table } }, 'consumer')
    setTestStatus(data as { ok?: boolean; error?: string; tables?: string[] })
    setTesting(false)
  }

  return (
    <div className="space-y-3">
      <div style={{ display: 'grid', gridTemplateColumns: '1fr 100px', gap: '8px' }}>
        <StyledInput
          label="Host"
          placeholder="localhost or db.example.com"
          value={host}
          onChange={(v) => updateDB({ host: v })}
        />
        <StyledInput
          label="Port"
          placeholder="5432"
          value={String(port)}
          onChange={(v) => updateDB({ port: parseInt(v) || 5432 })}
        />
      </div>
      <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: '8px' }}>
        <StyledInput
          label="Username"
          placeholder="postgres"
          value={user}
          onChange={(v) => updateDB({ user: v })}
        />
        <SecretInput
          label="Password"
          placeholder="••••••••"
          field="password"
          config={dbConfig}
          defaultSecretName={`pg-pwd-${host || 'db'}`}
          onChange={(patch) => updateDB(patch)}
        />
      </div>
      <StyledInput
        label="Database"
        placeholder="my_database"
        value={database}
        onChange={(v) => updateDB({ database: v })}
      />

      <button
        onClick={testConnection}
        disabled={testing || !host || !database || !user}
        style={{
          width: '100%',
          padding: '8px 12px',
          backgroundColor: testing ? '#9ca3af' : '#2563eb',
          color: '#fff',
          border: 'none',
          borderRadius: '6px',
          fontSize: '13px',
          fontWeight: 600,
          cursor: testing ? 'not-allowed' : 'pointer',
        }}
      >
        {testing ? 'Testing...' : 'Test Connection'}
      </button>

      {testStatus && (
        <div style={{
          padding: '8px 12px',
          borderRadius: '6px',
          fontSize: '12px',
          backgroundColor: testStatus.ok ? '#f0fdf4' : '#fef2f2',
          border: `1px solid ${testStatus.ok ? '#bbf7d0' : '#fecaca'}`,
          color: testStatus.ok ? '#166534' : '#991b1b',
        }}>
          {testStatus.ok ? (
            <>
              <strong>Connected!</strong>
              {testStatus.tables && testStatus.tables.length > 0 && (
                <div style={{ marginTop: '4px' }}>
                  Tables: {testStatus.tables.join(', ')}
                </div>
              )}
            </>
          ) : (
            <>{testStatus.error}</>
          )}
        </div>
      )}

      {testStatus?.ok && testStatus.tables && testStatus.tables.length > 0 ? (
        <StyledSelect
          label="Table"
          value={table}
          onChange={(v) => updateDB({ table: v, query: '' })}
          options={[
            { value: '', label: 'Select a table...' },
            ...testStatus.tables.map((t) => ({ value: t, label: t })),
          ]}
        />
      ) : (
        <StyledInput
          label="Table"
          placeholder="users"
          value={table}
          onChange={(v) => updateDB({ table: v })}
        />
      )}

      <StyledInput
        label="Custom Query (optional, overrides table)"
        placeholder="SELECT * FROM users WHERE active = true"
        value={query}
        onChange={(v) => updateDB({ query: v })}
      />

      <StyledInput
        label="Poll Interval (seconds, 0 = one-shot)"
        placeholder="0"
        value={String(pollInterval)}
        onChange={(v) => updateDB({ poll_interval_seconds: parseInt(v) || 0 })}
      />

      {deployedConnectionId ? (
        <div className="p-3 bg-green-50 dark:bg-green-900/20 border border-green-200 dark:border-green-800 rounded-md">
          <p className="text-xs text-green-600 dark:text-green-300">
            Pipeline deployed. The database consumer is running and publishing rows to NATS.
          </p>
        </div>
      ) : (
        <p className="text-xs text-neutral-500 dark:text-neutral-400 mt-2">
          Configure the source database, then deploy the pipeline to start pulling data.
        </p>
      )}
    </div>
  )
}

export function DatabaseProducerConfig({
  config,
  setConfig,
}: {
  config: Record<string, unknown>
  setConfig: (config: Record<string, unknown>) => void
}) {
  const [testStatus, setTestStatus] = useState<{ ok?: boolean; error?: string; tables?: string[] } | null>(null)
  const [testing, setTesting] = useState(false)

  const dbConfig = (config.database as Record<string, unknown>) || {}
  const host = (dbConfig.host as string) || ''
  const port = (dbConfig.port as number) || 5432
  const user = (dbConfig.user as string) || ''
  const password = (dbConfig.password as string) || ''
  const database = (dbConfig.database as string) || ''
  const table = (dbConfig.table as string) || ''
  const mode = (dbConfig.mode as string) || 'create_insert'

  const updateDB = (updates: Record<string, unknown>) => {
    setConfig({
      ...config,
      database: { ...dbConfig, ...updates },
    })
  }

  // Through the management API, which forwards to db-producer (#753).
  const testConnection = async () => {
    setTesting(true)
    setTestStatus(null)
    const data = await testDraftConnection({ type: 'database', database: { host, port, user, password, database } }, 'producer')
    setTestStatus(data as { ok?: boolean; error?: string; tables?: string[] })
    setTesting(false)
  }

  return (
    <div className="space-y-3">
      <div style={{ display: 'grid', gridTemplateColumns: '1fr 100px', gap: '8px' }}>
        <StyledInput
          label="Host"
          placeholder="localhost or db.example.com"
          value={host}
          onChange={(v) => updateDB({ host: v })}
        />
        <StyledInput
          label="Port"
          placeholder="5432"
          value={String(port)}
          onChange={(v) => updateDB({ port: parseInt(v) || 5432 })}
        />
      </div>
      <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: '8px' }}>
        <StyledInput
          label="Username"
          placeholder="postgres"
          value={user}
          onChange={(v) => updateDB({ user: v })}
        />
        <SecretInput
          label="Password"
          placeholder="••••••••"
          field="password"
          config={dbConfig}
          defaultSecretName={`pg-pwd-${host || 'db'}`}
          onChange={(patch) => updateDB(patch)}
        />
      </div>
      <StyledInput
        label="Database"
        placeholder="my_database"
        value={database}
        onChange={(v) => updateDB({ database: v })}
      />

      <button
        onClick={testConnection}
        disabled={testing || !host || !database || !user}
        style={{
          width: '100%',
          padding: '8px 12px',
          backgroundColor: testing ? '#9ca3af' : '#2563eb',
          color: '#fff',
          border: 'none',
          borderRadius: '6px',
          fontSize: '13px',
          fontWeight: 600,
          cursor: testing ? 'not-allowed' : 'pointer',
        }}
      >
        {testing ? 'Testing...' : 'Test Connection'}
      </button>

      {testStatus && (
        <div style={{
          padding: '8px 12px',
          borderRadius: '6px',
          fontSize: '12px',
          backgroundColor: testStatus.ok ? '#f0fdf4' : '#fef2f2',
          border: `1px solid ${testStatus.ok ? '#bbf7d0' : '#fecaca'}`,
          color: testStatus.ok ? '#166534' : '#991b1b',
        }}>
          {testStatus.ok ? (
            <>
              <strong>Connected!</strong>
              {testStatus.tables && testStatus.tables.length > 0 && (
                <div style={{ marginTop: '4px' }}>
                  Existing tables: {testStatus.tables.join(', ')}
                </div>
              )}
            </>
          ) : (
            <>{testStatus.error}</>
          )}
        </div>
      )}

      <StyledInput
        label="Target Table"
        placeholder="my_table"
        value={table}
        onChange={(v) => updateDB({ table: v })}
      />
      <p className="text-xs text-neutral-500 dark:text-neutral-400 mt-1">
        <code className="bg-neutral-100 dark:bg-neutral-800 px-1 rounded">table</code> or{' '}
        <code className="bg-neutral-100 dark:bg-neutral-800 px-1 rounded">schema.table</code>; a bare name goes to{' '}
        <code className="bg-neutral-100 dark:bg-neutral-800 px-1 rounded">public</code>.
      </p>

      <StyledSelect
        label="Write Mode"
        value={mode}
        onChange={(v) => updateDB({ mode: v })}
        options={[
          { value: 'create_insert', label: 'Create table + Insert rows' },
          { value: 'insert', label: 'Insert into existing table' },
        ]}
      />

      <p className="text-xs text-neutral-500 dark:text-neutral-400 mt-2">
        Data flowing through the pipeline will be written to this database. For testing, use <code className="bg-neutral-100 dark:bg-neutral-800 px-1 rounded">postgres-target</code> (port 5433).
      </p>
    </div>
  )
}
