# Apache Kafka

The Kafka connector (`kafka`) consumes from and produces to Kafka topics. It
supports plaintext and several SASL/TLS authentication mechanisms.

| `auth.mechanism` | Fields used |
| ---------------- | ----------- |
| `none`           | — |
| `sasl_plain`     | `username` + `password` |
| `sasl_scram`     | `username` + `password` |
| `mtls`           | `ca_cert`, `client_cert`, `client_key` |

## As a source (consumer)

A consumer node subscribes to `topic` as part of the consumer group named by
`group_id`, so offsets are tracked and load is shared across replicas. Each
record becomes a message.

Config bullets:

- `brokers` — list of bootstrap brokers (e.g. `["host:9092"]`).
- `topic` — the topic to subscribe to.
- `group_id` — consumer group id (consumer only).
- `auth.mechanism` — `none`, `sasl_plain`, `sasl_scram`, or `mtls`.
- `auth.username` — SASL username.
- Secret/cert fields — see Notes.

```json
{
  "type": "kafka",
  "kafka": {
    "brokers": ["broker1:9092", "broker2:9092"],
    "topic": "events",
    "group_id": "vrsky",
    "auth": {
      "mechanism": "sasl_scram",
      "username": "vrsky",
      "password_secret_id": "<field>_secret_id"
    }
  }
}
```

## As a destination (producer)

A producer node writes each incoming message to `topic`. `group_id` is not
used for producers.

Config bullets:

- `brokers` — bootstrap brokers.
- `topic` — the topic to write to.
- `auth` — same options as the consumer.

```json
{
  "type": "kafka",
  "kafka": {
    "brokers": ["broker1:9092"],
    "topic": "events-out",
    "auth": {
      "mechanism": "mtls",
      "ca_cert": "-----BEGIN CERTIFICATE-----...",
      "client_cert_secret_id": "<field>_secret_id",
      "client_key_secret_id": "<field>_secret_id"
    }
  }
}
```

## Notes

- **Secrets.** `password`, `client_cert`, and `client_key` typed in the UI are
  minted into encrypted tenant secrets at deploy and replaced with
  `<field>_secret_id` references. `ca_cert` and `username` are stored as
  plain config.
- **Test connection.** The Kafka worker exposes a `/test-connection`
  endpoint — use the **Test connection** button to verify broker reachability
  and auth before deploying.
- **Failed deliveries.** A destination without `brokers` or `topic` logs an
  error and fails each message, which goes to the DLQ on its first attempt
  with the error `kafka node has no brokers or topic` (#825). Fix the node, wait 5 minutes
  (the worker keeps a connection's config that long) and retry the messages
  from the DLQ (#734). Any failure to open the writer or to write (broker
  down, topic missing, auth refused) is retried and then dead-lettered too.
  Duplicates: when one node of a fan-out has a config error, the other nodes of that producer get the message again on a DLQ replay, and on each of the 5 attempts if another node failed in a way that is retried, because this producer keeps no record of which node took it. Fix the node quickly or expect duplicates (skip set for these four: #758).
  See the [operator troubleshooting guide](../operator/troubleshooting.md#which-failed-messages-reach-the-dlq).
- Partitioning, message keys, and other producer/consumer tuning are
  configured via the in-app pipeline editor (Property panel).
