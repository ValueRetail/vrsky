// Pre-deploy sample data and the converter's Test Transform, through the
// management API (#753).
//
// These were bare fetches at http://localhost:<worker-port>, which worked in
// docker compose and nowhere else. The workers now answer only the API, which
// checks the session, sets the workspace from it and applies the same URL
// rules as saving a pipeline.
import apiClient, { VRSkyAPIError } from '../../services/api'

/** What a connector answers: {ok, data | rows, error, …}. */
export type ConnectorAnswer = Record<string, unknown> & { ok?: boolean; error?: string }

// failure turns a rejected call into the {ok:false,error} the editors show.
// A connector's own refusal (400 "host required") arrives as an error with
// its body in details; an API refusal carries a message.
function failure(e: unknown): ConnectorAnswer {
  if (e instanceof VRSkyAPIError) {
    const d = e.details ?? {}
    if (d.ok === false && typeof d.error === 'string') return { ok: false, error: d.error }
    return { ok: false, error: e.message }
  }
  return { ok: false, error: e instanceof Error ? e.message : 'Could not reach the connector' }
}

/**
 * fetchConnectorSample asks the connector for `source` (the node config type,
 * e.g. 'kafka') for a few records from a draft config. Never throws: a
 * failure comes back as {ok:false,error}.
 */
export async function fetchConnectorSample(source: string, body: Record<string, unknown>): Promise<ConnectorAnswer> {
  try {
    const resp = await apiClient.post(`/api/v1/connector-sample/${encodeURIComponent(source)}`, body)
    return (resp.data ?? {}) as ConnectorAnswer
  } catch (e) {
    return failure(e)
  }
}

/**
 * testDraftConnection tests a draft node config ({type, <type>: {…}}) without
 * saving it, through POST /api/v1/connections/test. Never throws.
 */
export async function testDraftConnection(
  config: Record<string, unknown>,
  role: 'consumer' | 'producer',
): Promise<ConnectorAnswer> {
  try {
    const resp = await apiClient.post('/api/v1/connections/test', { ...config, role })
    return (resp.data ?? {}) as ConnectorAnswer
  } catch (e) {
    return failure(e)
  }
}

/**
 * databaseSettings is how a database node signs in, as the connector's editor
 * endpoints take it. Every database call uses it, so none leaves a setting
 * out: a saved node has password_secret_id and no password, and the connector
 * looks the password up (#887); sslmode has no field in the editor, but a node
 * that sets it must be tested the way it runs.
 */
export function databaseSettings(db: Record<string, unknown>): Record<string, unknown> {
  return {
    host: db.host,
    port: db.port || 5432,
    user: db.user,
    password: db.password,
    password_secret_id: db.password_secret_id,
    database: db.database,
    sslmode: db.sslmode,
  }
}

/** The converter's Test Transform: mappings and output settings run on sample data. */
export async function previewConversion(body: Record<string, unknown>): Promise<Record<string, unknown>> {
  const resp = await apiClient.post('/api/v1/converter-preview', body)
  return (resp.data ?? {}) as Record<string, unknown>
}
