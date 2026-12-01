# FaberOps Commercial License

`faber` uses a dual-licensing model that keeps the official community catalog permissively licensed under Apache-2.0 while protecting the operator platform under strong network copyleft or a commercial agreement.

## License Matrix

| Component | Repository / Paths | License |
| --- | --- | --- |
| Operator, Controller, Proba Web Console, CLI, Helm Chart, CRDs, Engine, Integrations, Evals | `faberops/faber` (`cmd/`, `api/`, `charts/`, `config/`, `deploy/`, `ui/`, `internal/`) | Dual-licensed: [GNU AGPL v3.0 or later](LICENSE) (`AGPL-3.0-or-later`) OR FaberOps Commercial License |
| Official FaberOps Catalog (Playbooks, Connectors, FailureSignatures, Validators) | `faberops/catalog` | Apache License 2.0 (`Apache-2.0`) |

## Open Source Use (GNU AGPL v3.0)

You may use, modify, and deploy the `faber` operator, Proba web console, CLI, and Helm chart under the terms of the [GNU Affero General Public License v3.0](LICENSE) (`AGPL-3.0-or-later`). Under AGPL-3.0, if you run a modified version as a network service or distribute derivative works, you must make the complete corresponding source code available under AGPL-3.0.

You may copy, modify, and redistribute packs from the official `faberops/catalog` repository under the permissive Apache License 2.0 (`Apache-2.0`) without AGPL-3.0 obligations.

## Enterprise Commercial License

Organizations that want to deploy or integrate the `faber` operator without GNU AGPL v3.0 copyleft requirements can purchase a FaberOps Commercial License.

Commercial License benefits include:

- **AGPL-3.0 Exemption**: Run modified builds, embed the operator into proprietary platforms, or offer managed services without AGPL-3.0 source-disclosure obligations.
- **White-Label and Attribution-Off Defaults**: Ship clean internal or customer-facing Git workflows with PR and commit attribution disabled by default (`--attribution=false` or per-repository `spec.attribution.enabled: false`) and custom branding options.
- **Enterprise Support and SLA**: Dedicated engineering support, priority security patches, and response-time SLAs for production Kubernetes fleets.
- **Custom Forge and Policy Guidance**: Architecture review for multi-cluster PostgreSQL HA, OIDC/RBAC governance, and air-gapped validator images.

## Contact

To request commercial licensing terms, enterprise pricing, or a custom SLA, contact [sales@faberops.dev](mailto:sales@faberops.dev).
