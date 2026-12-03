package skills

import (
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Skill load sources: the value recorded in kb.skill_load_events.source and
// kb.skill_usage_daily.source. One constant per counting site, so a new site
// cannot invent a spelling the migration's CHECK constraint would reject at
// runtime (it fails at insert instead of silently dropping the count).
const (
	// LoadSourceAgentTool is the native `skill` tool served inside an agent run.
	LoadSourceAgentTool = "agent-tool"
	// LoadSourceMCPGet is MCP get_skill, which external clients call without
	// creating a kb.agent_runs row.
	LoadSourceMCPGet = "mcp-get"
	// LoadSourceBackfill is history reconstructed from kb.agent_run_tool_calls
	// by migration 00346. It is not a measured load.
	LoadSourceBackfill = "backfill"
)

// SkillLoadEvent is one append-only row in kb.skill_load_events: a skill body
// that was actually served. It is the audit trail behind the daily rollup, not
// the insights read path (which reads kb.skill_usage_daily only).
type SkillLoadEvent struct {
	bun.BaseModel `bun:"table:kb.skill_load_events,alias:sle"`

	ID                uuid.UUID  `bun:"id,pk,type:uuid,default:gen_random_uuid()" json:"id"`
	SkillID           uuid.UUID  `bun:"skill_id,type:uuid,notnull"                json:"skillId"`
	ProjectID         uuid.UUID  `bun:"project_id,type:uuid,notnull"              json:"projectId"`
	AgentID           *uuid.UUID `bun:"agent_id,type:uuid"                        json:"agentId,omitempty"`
	AgentDefinitionID *uuid.UUID `bun:"agent_definition_id,type:uuid"             json:"agentDefinitionId,omitempty"`
	RunID             *uuid.UUID `bun:"run_id,type:uuid"                          json:"runId,omitempty"`
	ActorType         string     `bun:"actor_type,type:text,notnull"              json:"actorType"`
	ActorID           *uuid.UUID `bun:"actor_id,type:uuid"                        json:"actorId,omitempty"`
	Source            string     `bun:"source,type:text,notnull"                  json:"source"`
	CreatedAt         time.Time  `bun:"created_at,type:timestamptz,notnull,default:now()" json:"createdAt"`
}

// SkillUsageDaily is one row in kb.skill_usage_daily: loads of a skill for one
// agent definition (or the NULL/unattributed bucket), project, source and UTC
// day. The writer upserts it in the same transaction as the event.
//
// The key is the table's named unique constraint, not a primary key, and the
// tag has to say so. bun infers NOT NULL from `pk` (schema/table.go: a `pk`
// option sets NotNull alongside IsPK), which would describe
// agent_definition_id as NOT NULL — but the column is deliberately nullable:
// unattributed loads (external MCP tokens, system) carry a NULL definition id,
// and migration 00346's `UNIQUE NULLS NOT DISTINCT` is what makes that bucket a
// single row for the upsert. `unique:` records the constraint without claiming
// NOT NULL, and the four genuinely non-nullable key columns say `notnull`
// explicitly. TestModelsMatchMigratedSchema fails if this drifts either way.
type SkillUsageDaily struct {
	bun.BaseModel `bun:"table:kb.skill_usage_daily,alias:sud"`

	SkillID           uuid.UUID  `bun:"skill_id,unique:skill_usage_daily_unique,notnull,type:uuid"            json:"skillId"`
	AgentDefinitionID *uuid.UUID `bun:"agent_definition_id,unique:skill_usage_daily_unique,type:uuid"          json:"agentDefinitionId,omitempty"`
	ProjectID         uuid.UUID  `bun:"project_id,unique:skill_usage_daily_unique,notnull,type:uuid"          json:"projectId"`
	Source            string     `bun:"source,unique:skill_usage_daily_unique,notnull,type:text"              json:"source"`
	Day               time.Time  `bun:"day,unique:skill_usage_daily_unique,notnull,type:date"                 json:"day"`
	Loads             int64      `bun:"loads,type:bigint,notnull"                                             json:"loads"`
	LastLoadAt        time.Time  `bun:"last_load_at,type:timestamptz,notnull"                                 json:"lastLoadAt"`
}

// SkillLoad describes one load of a skill, handed to the repository at the
// moment the body is served. Optional ids are empty strings when the load has
// no such attribution (an external MCP client has no agent and no run).
type SkillLoad struct {
	SkillID           uuid.UUID
	ProjectID         string
	AgentID           string // kb.agents.id
	AgentDefinitionID string // kb.agent_definitions.id
	RunID             string // kb.agent_runs.id
	ActorType         string // agent | user | system | source (the auth.WithActor vocabulary)
	ActorID           string // uuid of the actor, when the actor has one
	Source            string // one of the LoadSource* constants
}
