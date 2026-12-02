import SecretInput from './SecretInput'
import { StyledInput } from './StyledFields'

// RetailheroCatalogueReportConfigEditor (#898): the destination that carries
// Bifrost's catalogue reports to Retailhero. Stores
// config.retailhero_catalogue_report = {url, token, store_id}. token is minted
// into the secrets vault on deploy (SECRET_FIELDS) and replaced by
// token_secret_id; the connector refuses it inline.

const hintStyle: React.CSSProperties = { fontSize: '11px', color: '#6b7280', marginBottom: '12px' }

export default function RetailheroCatalogueReportConfigEditor({
  config,
  setConfig,
}: {
  config: Record<string, unknown>
  setConfig: (config: Record<string, unknown>) => void
}) {
  const c = (config.retailhero_catalogue_report as Record<string, unknown>) || {}
  const update = (patch: Record<string, unknown>) =>
    setConfig({ ...config, retailhero_catalogue_report: { ...c, ...patch } })

  return (
    <div className="space-y-3">
      <StyledInput
        label="Retailhero report intake URL"
        placeholder="https://retailhero.example.com/api/v1/pos-publication/catalogue-reports"
        value={(c.url as string) || ''}
        onChange={(v) => update({ url: v })}
      />
      <SecretInput
        label="Retailhero credential"
        placeholder="The tenant workload bearer Retailhero issued for its POS intake"
        field="token"
        config={c}
        defaultSecretName="retailhero-intake-token"
        onChange={(patch) => update(patch)}
      />
      <StyledInput
        label="Retailhero store ID"
        placeholder="D1-store-5"
        value={(c.store_id as string) || ''}
        onChange={(v) => update({ store_id: v })}
      />
      <div style={hintStyle}>
        Each message is one line of Bifrost&apos;s catalogue reports. It goes to Retailhero as it is, one at a time in
        the report&apos;s seq order, for this store. A report Retailhero refuses ends in the DLQ.
      </div>
    </div>
  )
}
