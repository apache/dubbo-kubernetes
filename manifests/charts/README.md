# Dubbod Helm Charts

The charts in this directory are the source for every
supported install path:

- `base`: cluster-wide resources (CRDs). Install first.
- `dubbod`: the dubbo control plane.

Each chart defines its defaults directly in its `values.yaml`. Override values
with standard Helm flags (`-f` / `--set`):

```shell
helm template dubbod ./manifests/charts/dubbod \
  -f my-values.yaml --set agent.image=my-registry/agent:tag
```

When installing through `dubboctl` / `dubboop`, profiles in `manifests/profiles/`
select which components are enabled and pass any profile or user `spec.values`
overrides on top of each chart's `values.yaml`.
