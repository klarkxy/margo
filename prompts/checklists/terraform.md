# Terraform and IaC review checklist

Focus on destructive state transitions, security misconfigurations, and secret exposure:

- **Destructive state and lifecycle hazards**: Flag renamed resources, switched `count` indices (where `for_each` is needed), or `ForceNew` attribute changes lacking `moved` blocks or `create_before_destroy` that trigger unintended destroy-and-recreate on stateful infrastructure (databases, storage, KMS keys, queues).
- **Network and IAM exposure**: Check for wildcard IAM permissions (`*` actions or resources), public ingress (`0.0.0.0/0` or `::/0`) on admin, database, or internal ports, publicly readable/writable storage buckets, and weakened trust policies.
- **Encryption and data protection**: Flag disabled encryption at rest or in transit, unencrypted backups/snapshots/state backends, disabled audit logging, and missing `prevent_destroy` on critical stateful data stores.
- **Secrets and sensitive outputs**: Watch for hardcoded credentials, keys, or tokens in `.tf`/`.tfvars`, sensitive attributes exposed in `output` blocks without `sensitive = true`, and secrets injected into plaintext user-data, tags, or plan diffs.
- **Ordering and version drift**: Check for implicit dependency races missing `depends_on` or resource references, `create_before_destroy` name collisions on fixed resource names, and unpinned provider or module versions allowing breaking changes.
