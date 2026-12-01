package extraction

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// schemaParityDiffsTotal counts the name-level differences the startup schema
// parity sweep found, by kind (offered_set, missing). A non-zero rate after a
// deploy is the metric signal that the extraction view and the compiled view
// disagree for some project; the matching WARN carries SchemaParityAlertMarker
// for log-based alerting.
//
// It is not labelled by project id: the label would have one series per project
// on the deployment, which grows without bound as projects are created and
// deleted.
var schemaParityDiffsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "extraction_schema_parity_differences_total",
	Help: "Total schema parity differences found by the startup sweep, by kind (offered_set, missing).",
}, []string{"kind"})

// schemaParityDifferingProjects is the number of live projects the most recent
// startup sweep found differing (offered-set differences or a Missing entry).
// Projects the sweep could not read are counted in the WARN, not here: they are
// unverified rather than differing.
var schemaParityDifferingProjects = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "extraction_schema_parity_differing_projects",
	Help: "Live projects the most recent startup schema parity sweep found differing.",
})
