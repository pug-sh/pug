package nats

// Subject constants for NATS publishing
const (
	// Device subjects
	DeviceOpsSubject = "devices.ops"

	// Profile subjects, each with the consumer of the one worker that stores it. A message it gave
	// up on is in the DLQ stream too.
	ProfilesStream          = "profiles"
	ProfileIdentifySubject  = "profiles.identify"
	ProfileAliasSubject     = "profiles.alias"
	ProfileUpsertSubject    = "profiles.upsert"
	ProfileIdentifyConsumer = "profile-identify-processor-durable"
	ProfileAliasConsumer    = "profile-alias-processor-durable"
	ProfileUpsertConsumer   = "profile-upsert-processor-durable"
	DLQProfilesStream       = "dlq-profiles"

	// Campaign subjects
	CampaignScheduledSubject = "campaigns.scheduled"

	// Delivery subjects
	DeliveryEventsSubject = "deliveries.events"

	// Events, stored by the events worker's consumer. A batch it gave up on is in the DLQ
	// stream too.
	EventsStream        = "events"
	EventsConsumer      = "events-writer-durable"
	EventsIngestSubject = "events.ingest"
	DLQEventsStream     = "dlq-events"

	// Session replay. Each uploaded chunk waits here, whole, for `pug cron recordings`.
	// Publishers add the chunk's group: recordings.chunks.<group>.
	RecordingsStream        = "recordings"
	RecordingsChunksSubject = "recordings.chunks"

	// Misc subjects
	MiscEmailJobsSubject = "misc.email.jobs"

	// Dead letter queue subjects mirror the ingest subject hierarchy.
	// Subscribe to "dlq.>" for all DLQ messages, or "dlq.profiles.>" for a domain.
	DLQDevicesSubject          = "dlq.devices.ops"
	DLQCampaignsSubject        = "dlq.campaigns.scheduled"
	DLQDeliveriesSubject       = "dlq.deliveries.events"
	DLQEventsSubject           = "dlq.events.ingest"
	DLQMiscEmailSubject        = "dlq.misc.email.jobs"
	DLQProfilesIdentifySubject = "dlq.profiles.identify"
	DLQProfilesAliasSubject    = "dlq.profiles.alias"
	DLQProfilesUpsertSubject   = "dlq.profiles.upsert"
)
