# Observability operations

The `analytics` Argo Application renders
[`apps/analytics/kustomization.yaml`](apps/analytics/kustomization.yaml), but its
name and source path are retained only to preserve stable Argo ownership. The
deployed contents are the observability stack:

| Service | Purpose | Entry point |
| --- | --- | --- |
| Grafana | Dashboards and log exploration | `http://grafana.barleta.local` |
| Loki | Persistent log storage | Cluster-internal service |
| Alloy | Kubernetes log collection | DaemonSet on cluster nodes |

Loki data is stored on the `loki-storage` PVC. Do not delete the `analytics`
namespace or that PVC while the legacy Application path remains in use.

Airflow, DataHub, Elasticsearch, Metabase, Superset, and the UCI loader were
retired in December 2026. Their databases and persistent volumes are not part
of the observability stack.
