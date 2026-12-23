# Protobuf and GraphQL schema review checklist

Focus on wire/API backward compatibility, contract breaks, and schema security:

- **Protobuf wire compatibility**: Flag renumbered or reused field numbers/names without `reserved`, incompatible scalar wire-type changes (such as `int32` to `sint32` or `string` to `bytes` with non-UTF-8 data), `repeated` cardinality or `oneof` membership changes, and removed or renamed enum values used in JSON serialization. Do not flag toggling `packed` on packable repeated numeric scalars alone unless a legacy parser requires one form.
- **Protobuf defaults and bounds**: Verify new enums define a zero sentinel (`*_UNSPECIFIED = 0`) so unset fields do not silently match a real variant; watch for unbounded `repeated`, `bytes`, or `string` fields on external RPCs without validation limits.
- **GraphQL breaking changes**: Flag removed or renamed fields, arguments, or enum values; making an optional input argument non-null (`!`) or changing a non-null output field to nullable (or changing its type), which breaks existing clients.
- **GraphQL authorization and DoS**: Verify newly exposed fields, mutations, and nested object edges enforce authentication and ownership checks; watch for unbounded list fields lacking pagination limits, cyclic graph edges enabling query-depth/complexity DoS, and internal fields or PII leaking in schema types.
