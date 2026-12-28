# contrib

- **Terraform provider** has moved to its own repo: [Sovforge/terraform-provider-scutum](https://github.com/Sovforge/terraform-provider-scutum) (to be published as `registry.terraform.io/Sovforge/scutum`; until its first release, build it from source). The Terraform Registry requires providers to live in a repo named `terraform-provider-<name>`, so it no longer lives under `contrib/`.
- **Pulumi provider** has moved to its own repo: [Sovforge/pulumi-scutum](https://github.com/Sovforge/pulumi-scutum). It's not on the package registries yet; once released it will be on npm (`@sovforge/pulumi-scutum`), PyPI (`pulumi_scutum`), NuGet (`Sovforge.Scutum`), Maven Central (`io.github.sovforge:scutum`) and as a Go module. It's a bridged provider built on top of `terraform-provider-scutum`.
- **`grafana/`**: pre-built Grafana dashboard (`scutum-dashboard.json`) for the Prometheus metrics exposed at `/api/metrics` — see the main [README](../README.md) for setup.
