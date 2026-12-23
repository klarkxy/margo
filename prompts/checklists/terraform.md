# Terraform and IaC review checklist

Focus on destructive state transitions, security misconfigurations, and secret exposure:

- **Destructive state and lifecycle hazards**: Flag pure address or index refactors (renaming resources or migrating `count` to `for_each`) lacking `moved` blocks, and separately flag `ForceNew` attribute changes that force destroy-and-recreate on stateful infrastructure (databases, storage, KMS keys, queues) regardless of `moved`; note that `create_before_destroy` only changes replacement order and does not prevent replacement or data loss.
- **Network and IAM exposure**: Check for wildcard IAM permissions (`*` actions or resources), public ingress (`0.0.0.0/0` or `::/0`) on admin, database, or internal ports, publicly readable/writable storage buckets, and weakened trust policies.
- **Encryption and data protection**: Flag disabled encryption at rest or in transit, unencrypted backups/snapshots/state backends, disabled audit logging, and missing `prevent_destroy` when the change introduces destroy/replace risk on critical stateful data stores or violates repository policy.
- **Secrets and sensitive outputs**: Watch for hardcoded credentials, keys, or tokens in `.tf`/`.tfvars`, sensitive attributes exposed in `output` blocks without `sensitive = true`, and secrets injected into plaintext user-data, tags, or plan diffs.
- **Ordering and version drift**: Check for implicit dependency races missing `depends_on` or resource references, `create_before_destroy` name collisions on fixed resource names, and unpinned provider or module versions allowing breaking changes.
