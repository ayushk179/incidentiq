package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// QueueStats is the job queue's state, read from the database.
type QueueStats struct {
	Pending    int           // waiting, due or not
	InProgress int           // claimed by a worker
	OldestDue  time.Duration // how long the oldest due PENDING job has waited; 0 if none
}

// queueTimeout bounds the query: a scrape must stay fast even when the
// database is slow, and then reports incidentiq_queue_up 0.
const queueTimeout = time.Second

// RegisterQueue adds the queue gauges, read from stats at every scrape.
//
// Reading at scrape time (a custom Collector) rather than keeping counters
// in this process gives the queue's real state across every replica: a
// pod only knows its own work, the database knows all of it.
func (m *Metrics) RegisterQueue(stats func(context.Context) (QueueStats, error)) {
	m.reg.MustRegister(&queueCollector{stats: stats})
}

var (
	queueJobsDesc = prometheus.NewDesc(namespace+"_queue_jobs",
		"Active jobs in the queue by status (PENDING, IN_PROGRESS). Finished jobs are counted by incidentiq_investigations_total.",
		[]string{"status"}, nil)
	queueOldestDesc = prometheus.NewDesc(namespace+"_queue_oldest_due_seconds",
		"Age of the oldest PENDING job that is due to run: grows when workers are stuck or saturated.", nil, nil)
	queueUpDesc = prometheus.NewDesc(namespace+"_queue_up",
		"1 if the queue state could be read at this scrape, 0 if the database did not answer.", nil, nil)
)

type queueCollector struct {
	stats func(context.Context) (QueueStats, error)
}

func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- queueJobsDesc
	ch <- queueOldestDesc
	ch <- queueUpDesc
}

func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), queueTimeout)
	defer cancel()
	s, err := c.stats(ctx)
	if err != nil {
		// Absent gauges, not zeros: "0 pending" would be a lie.
		ch <- prometheus.MustNewConstMetric(queueUpDesc, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(queueUpDesc, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(queueJobsDesc, prometheus.GaugeValue, float64(s.Pending), "PENDING")
	ch <- prometheus.MustNewConstMetric(queueJobsDesc, prometheus.GaugeValue, float64(s.InProgress), "IN_PROGRESS")
	ch <- prometheus.MustNewConstMetric(queueOldestDesc, prometheus.GaugeValue, s.OldestDue.Seconds())
}
