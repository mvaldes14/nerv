# Investigation evaluation suite

`task evals` runs deterministic, offline tests against client-go fake clients. The runner uses the exact production `kubernetes.Client.Execute` tool contract consumed by both query and diagnostic investigations. It never creates a Kubernetes client from kubeconfig, contacts a cluster, or needs model credentials. Versioned scenarios live in `fixtures/v1.json`; each includes natural-language wording, paraphrases, exact tool arguments, and structured assertions. Add fixtures by version rather than silently changing prior expected data.

The offline contract currently covers complete pod counts and product scoping, pending and crash-looping pod identity, and unknown-resource rejection. It validates tool evidence, not model-generated natural-language answers.

Run:

```sh
task evals
```

Live Agent Gateway evaluation and result artifact generation are not implemented yet. Do not treat these offline tool-contract checks as a model-quality baseline.
