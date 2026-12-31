# Model routing

Start with three explicit task tiers: routine bounded edits, multi-file implementation/review, and high-uncertainty planning or diagnosis. The manifest sets allowed models, budgets and data destinations. A deterministic router selects from the tier and profile, logs the reason, estimated cost and final outcome, and never grants more tool permission because a model was selected.

Model routing may optionally consult a pluggable, provider-agnostic routing evaluator in shadow mode. Give the evaluator a scoped packet containing task type, short relevant excerpts, public-safe metadata, candidate routes and measured outcomes; send no secrets, credentials or full private artifacts. The evaluator can recommend a model/worker route, but deterministic code applies allowlists, budgets, availability, data-destination and security policy. Record both the recommendation and the applied route.

Run shadow comparisons on representative factory tasks across the three tiers. Compare verified acceptance quality, review findings, retries, latency and **total** cost including failed attempts and verification. Activate evaluator-driven routing only when quality is maintained and total cost is lower than the baseline, with a documented rollback threshold. Until then, its output cannot change live routing.
