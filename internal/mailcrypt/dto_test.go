package mailcrypt

import (
	"filippo.io/age"
	dto "github.com/prometheus/client_model/go"
)

type ageIdentity = age.Identity

type dtoMetric struct{ d dto.Metric }

func (m *dtoMetric) m() *dto.Metric { return &m.d }
func (m *dtoMetric) count() uint64  { return m.d.GetHistogram().GetSampleCount() }
