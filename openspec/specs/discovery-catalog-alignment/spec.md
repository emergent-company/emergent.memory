# discovery-catalog-alignment Specification

## Purpose

Define how discovery uses the built-in schema.org catalog as its canonical vocabulary: which canonical types the type-discovery prompt offers, when a discovered type is installed under a catalog parent, how an invented relationship name is normalised onto the catalog's vocabulary, and how relationship endpoint lists survive both repeated discovery runs and an incremental apply.

## Requirements

### Requirement: Type-phase catalog hints

The type-discovery prompt SHALL offer the canonical catalog types a batch's documents lexically resemble, when hints are enabled and the type is not already installed, so the model reuses a canonical name instead of inventing a synonym.

#### Scenario: Resembling types are offered

- **WHEN** a batch's purpose and documents lexically resemble catalog types `Movie`, `Person` and `Organization`
- **THEN** the type-discovery prompt SHALL list those names with their catalog parent and description

#### Scenario: Installed types are not offered twice

- **WHEN** the project already holds `Person`
- **THEN** the hint list SHALL NOT include `Person` and the prompt SHALL list it only in the installed-types section

#### Scenario: Hints are bounded

- **WHEN** many catalog types resemble the batch
- **THEN** at most 15 hints SHALL reach the prompt, and the query text SHALL be bounded to 4000 runes before resolution

#### Scenario: Hints can be disabled

- **WHEN** `DISCOVERY_CATALOG_HINTS` is `0`, `false`, `off` or `no`
- **THEN** no hint section SHALL be added to the prompt

### Requirement: Canonicalise before relationship discovery

The semantic type merge onto the project's existing types SHALL run before the relationship phase, so the relationship prompt and the edges it returns name canonical types.

#### Scenario: Relationship prompt lists canonical names

- **WHEN** the classifier merges a discovered `Film` onto the taxonomy's `Movie`
- **THEN** the relationship prompt SHALL list `Movie` (with its catalog properties) and SHALL NOT list `Film`

#### Scenario: Stored endpoints are canonical

- **WHEN** relationship discovery names a type the type phase merged
- **THEN** the stored relationship endpoint SHALL be the merged canonical name

### Requirement: Catalog parent projection

A discovered type that names or aliases a catalog type the project does not already own SHALL be installed under the catalog's declared parent, so the registry tree matches the catalog's hierarchy.

#### Scenario: Aligned type carries its parent

- **WHEN** discovery accepts `Movie` and the catalog declares `Movie` under `CreativeWork`
- **THEN** the installed pack definition SHALL declare parent `CreativeWork` and the install tree gate SHALL validate and project it

#### Scenario: Alias match carries the parent

- **WHEN** a discovered `Film` aligns to catalog `Movie`
- **THEN** it SHALL be installed under `CreativeWork`

#### Scenario: Installed type keeps its edge

- **WHEN** the project already holds the type under a parent it shaped itself
- **THEN** discovery SHALL NOT re-parent it

#### Scenario: Unknown type stays a root child

- **WHEN** the catalog does not define the discovered type
- **THEN** it SHALL be installed with no declared parent and default to the reserved root

### Requirement: Endpoint-aware relationship normalisation

An invented relationship name SHALL be renamed onto a catalog name only when the catalog declares that name for the discovered endpoint pair.

#### Scenario: Matching pair is renamed

- **WHEN** `appears_in` is discovered between `Movie` and `Person` and the catalog declares `featured_actor` for that pair
- **THEN** the relation SHALL be renamed to `featured_actor`

#### Scenario: Non-matching pair keeps its name

- **WHEN** `features_person` is discovered between two types the catalog does not relate as `featured_actor`
- **THEN** the relation SHALL keep its invented name and the decision SHALL be logged at debug level

#### Scenario: Plural endpoint declarations match

- **WHEN** the catalog declares a relationship with plural source/target lists and the discovered pair is one of them
- **THEN** the rename SHALL apply

### Requirement: Multi-pair relationship schemas

Two discovered pairs that normalise onto one catalog relationship name SHALL union their endpoint lists in the installed pack instead of one overwriting the other, and a later run SHALL NOT drop an endpoint an earlier run contributed to the same name.

#### Scenario: Colliding pairs keep both endpoints

- **WHEN** `Movie -> Person` and `TVSeries -> Person` both normalise to `featured_actor`
- **THEN** the installed `featured_actor` schema SHALL list both `Movie` and `TVSeries` as sources and `Person` as the target

#### Scenario: A later run keeps earlier endpoints

- **WHEN** the current pack already declares `featured_actor` with sources `Movie` and `TVSeries`, and a new run rediscovers only `Episode -> Person`
- **THEN** the reconciled schema SHALL list `Movie`, `TVSeries` and `Episode` as sources, with the new run's description

### Requirement: Reconcile reads project state immediately before writing

The discovery run SHALL re-read the project's registered type names and current discovered pack immediately before reconciling and writing the pack, so an apply that lands while the relationship phase runs cannot be replaced from a pre-apply snapshot or re-parented by discovery.

#### Scenario: A pack applied mid-run is not overwritten from a stale snapshot

- **WHEN** a pending pack is applied after the run's first state read and before its pack write
- **THEN** the reconcile SHALL use the post-apply registered types and pack

### Requirement: Apply prunes relationship endpoints

The discovery apply SHALL narrow a relationship's endpoint lists to the accepted types, dropping the edge only when one side has no endpoint left.

#### Scenario: Partially accepted endpoints survive

- **WHEN** a relationship lists sources `Vehicle` and `Dropped` and `Vehicle` is accepted
- **THEN** the installed relationship SHALL list only `Vehicle` as a source and SHALL still be installed

#### Scenario: Empty side drops the edge

- **WHEN** no target of a relationship is accepted
- **THEN** the relationship SHALL be dropped from the installed pack
