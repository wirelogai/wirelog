package chserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"text/template"
)

const (
	// Database holds every WireLog table.
	Database = "wirelog"
	// BucketCollection is the ClickHouse named collection that carries the
	// backup bucket's address and credentials.
	BucketCollection = "wirelog_bucket"

	mainUser  = "wirelog"
	queryUser = "wirelog_query"

	bytesPerMB = 1 << 20
	// Share of the server cap, in percent, that one statement may use.
	mainMemoryPercent  = 75
	queryMemoryPercent = 50
	// And what all statements of the query user may use together.
	queriesMemoryPercent = 60
	// No further merge starts while merges use this much.
	mergesMemoryPercent = 25
	// What all statements together may keep on disk, as a multiple of the cap.
	tempDiskShare       = 4
	maxMarkCacheMB      = 128
	markCacheShare      = 32
	maxConditionCacheMB = 64
	conditionCacheShare = 32
	maxCompiledCacheMB  = 16
	compiledCacheShare  = 64

	// Limits below smallMemoryMB, and below mediumMemoryMB, get smaller buffers
	// and fewer threads. From mediumMemoryMB on, ClickHouse works as it would alone.
	smallMemoryMB  = 1024
	mediumMemoryMB = 2048

	// Disk-spilling thresholds as fractions of the ClickHouse memory cap.
	spillBudgetShare        = 16 // max_bytes_before_external_group_by / sort / join
	twoLevelGroupByShare    = 32 // must stay below external group-by threshold
	twoLevelGroupByMaxBytes = 50 * bytesPerMB
	minExtSortBlockShare    = 64
	minExtSortBlockMaxBytes = 100 * bytesPerMB
	prefExtSortBlockShare   = 128
	prefExtSortBlockMax     = 16 * bytesPerMB

	privateFile os.FileMode = 0o600
	privateDir  os.FileMode = 0o700
)

var errBucketURL = errors.New("the bucket URL is not valid")

// Bucket is where ClickHouse writes and reads native backups. The credentials
// go into the config file and never into SQL.
type Bucket struct {
	// URL is the bucket plus prefix, such as https://host/bucket/prefix.
	URL       string
	Region    string
	KeyID     string
	KeySecret string
}

// hostPort returns the bucket's host with its port, also when that is implied.
func (b *Bucket) hostPort() (string, error) {
	if b == nil {
		return "", nil
	}
	u, err := url.Parse(b.URL)
	if err != nil {
		return "", errBucketURL // the parse error repeats the URL
	}
	port := u.Port()
	switch {
	case port != "":
	case u.Scheme == "https":
		port = "443"
	default:
		port = "80"
	}
	return u.Hostname() + ":" + port, nil // ClickHouse knows IPv6 without brackets here
}

type configValues struct {
	Bucket                     *Bucket
	BucketHost                 string
	DataDir                    string
	UsersPath                  string
	Database                   string
	Collection                 string
	MainUser                   string
	QueryUser                  string
	MainHash                   string
	QueryHash                  string
	Port                       int
	ServerMemory               int64
	MainMemory                 int64
	QueryMemory                int64
	QueriesMemory              int64
	MergesMemory               int64
	TempDisk                   int64
	MarkCache                  int64
	IndexCache                 int64
	ConditionCache             int64
	CompiledCache              int64
	MaxFreeThreads             int
	IOQueueSize                int
	SmallQueueSize             int
	PartsLoadThreads           int
	OutdatedLoadThreads        int
	SeparateArenas             int
	BackgroundPoolSize         int
	BackgroundConcurrencyRatio int
	FreePoolEntries            int
	MaxCompressBlockSize       int64
	MergeMaxBlockSize          int
	MergeMaxBlockSizeBytes     int64
	MaxMergeDelayedStreams     int
	MaxPartsToMergeAtOnce      int
	PartsToDelayInsert         int
	PartsToThrowInsert         int
	MinInsertBlockSizeRows     int
	MinInsertBlockSizeBytes    int64
	MaxInsertBlockSize         int
	DefaultMaxBlockSize        int
	QueryThreads               int
	QueryFinalThreads          int
	ExternalGroupByBytes       int64
	TwoLevelGroupByBytes       int64
	ExternalSortBytes          int64
	PreferExtSortBlockBytes    int64
	MinExtSortBlockBytes       int64
	JoinMaxBytes               int64
	BackupThreads              int
	RestoreThreads             int
	DownloadThreads            int
	S3MinUploadPartSize        int64
	S3MaxSinglePartUploadSize  int64
	S3MaxInflightParts         int
	S3ParallelPartUpload       int
}

//nolint:gochecknoglobals // constant after initialization
var templateFuncs = template.FuncMap{"x": func(v any) (string, error) {
	var out bytes.Buffer
	err := xml.EscapeText(&out, fmt.Append(nil, v))
	if err != nil {
		return "", fmt.Errorf("escape config value: %w", err)
	}
	return out.String(), nil
}}

// The file is complete on purpose: nothing is inherited from the image, so no
// extra port, user or system log can appear with a new base image. System logs
// exist only when they are named here. Unbounded ones once filled a 98 GB disk.
//
//nolint:gochecknoglobals // constant after initialization
var serverTemplate = template.Must(template.New("config.xml").Funcs(templateFuncs).Parse(`<clickhouse>
  <!-- A failed statement is reported to whoever sent it and kept in query_log.
       Here it would add its text and a long stack trace to the container's log.
       Synchronous logging skips two 65,536-entry queues (~8 MiB) and a thread;
       at warning level with executeQuery/TCPHandler off, almost nothing is logged.
       MergeMutateSelectedEntry warns each time that a merge has to wait for its turn,
       which was thousands of lines during a load. -->
  <logger>
    <level>warning</level><console>1</console><async>0</async>
    <levels>
      <executeQuery>none</executeQuery><TCPHandler>none</TCPHandler>
      <MergeMutateSelectedEntry>none</MergeMutateSelectedEntry>
    </levels>
  </logger>

  <listen_host>127.0.0.1</listen_host>
  <tcp_port>{{x .Port}}</tcp_port>

  <path>{{x .DataDir}}/</path>
  <tmp_path>{{x .DataDir}}/tmp/</tmp_path>
  <user_files_path>{{x .DataDir}}/user_files/</user_files_path>
  <format_schema_path>{{x .DataDir}}/format_schemas/</format_schema_path>
  <default_database>default</default_database>
  <default_profile>default</default_profile>
  <user_directories><users_xml><path>{{x .UsersPath}}</path></users_xml></user_directories>
  <access_control_improvements>
    <select_from_system_db_requires_grant>true</select_from_system_db_requires_grant>
    <select_from_information_schema_requires_grant>true</select_from_information_schema_requires_grant>
    <settings_constraints_replace_previous>true</settings_constraints_replace_previous>
  </access_control_improvements>

  <max_server_memory_usage>{{x .ServerMemory}}</max_server_memory_usage>
  <!-- The default is half of the host's memory. Merges start in numbers after a
       restore and took what the restore itself still needed. -->
  <merges_mutations_memory_usage_soft_limit>{{x .MergesMemory}}</merges_mutations_memory_usage_soft_limit>
  <!-- A subquery can carry settings of its own, beyond the limits of its user's
       profile. These two bind every statement. -->
  <max_temporary_data_on_disk_size>{{x .TempDisk}}</max_temporary_data_on_disk_size>
  <concurrent_threads_soft_limit_num>16</concurrent_threads_soft_limit_num>
  <!-- Size the server backup/restore pools to match the configured transfer threads. -->
  <backup_threads>{{x .BackupThreads}}</backup_threads>
  <restore_threads>{{x .RestoreThreads}}</restore_threads>
  <!-- Measure this process, not the container, which also holds the supervisor. -->
  <memory_worker_use_cgroup>0</memory_worker_use_cgroup>
  <!-- Otherwise the limit also counts what memory use would reach if it went on
       growing, and loading the program file after a start looks like growth. -->
  <memory_worker_rss_speculative_reserve_ratio>0</memory_worker_rss_speculative_reserve_ratio>
  <mark_cache_size>{{x .MarkCache}}</mark_cache_size>
  <index_mark_cache_size>{{x .IndexCache}}</index_mark_cache_size>
  <index_uncompressed_cache_size>0</index_uncompressed_cache_size>
  <uncompressed_cache_size>0</uncompressed_cache_size>
  <mmap_cache_size>0</mmap_cache_size>
  <compiled_expression_cache_size>{{x .CompiledCache}}</compiled_expression_cache_size>
  <query_condition_cache_size>{{x .ConditionCache}}</query_condition_cache_size>
  <query_cache><max_size_in_bytes>0</max_size_in_bytes></query_cache>
  <!-- Dumps would hold events and the bucket's secret, and fill the volume. -->
  <core_dump><size_limit>0</size_limit></core_dump>
  <max_concurrent_queries>50</max_concurrent_queries>
  <!-- Reap idle global threads after bursts instead of keeping up to 1,000 alive
       with their stacks, ThreadStatus, and jemalloc caches. -->
  <max_thread_pool_free_size>{{x .MaxFreeThreads}}</max_thread_pool_free_size>
  <!-- These five static pools reserve their full queue vector (~2 MiB each at the
       10,000 default) at startup. Queue sizes must be >= their pool size or
       ClickHouse clamps them back up. backups_io_thread_pool_queue_size stays unlimited. -->
  <io_thread_pool_queue_size>{{x .IOQueueSize}}</io_thread_pool_queue_size>
  <format_parsing_thread_pool_queue_size>{{x .SmallQueueSize}}</format_parsing_thread_pool_queue_size>
  <prefixes_deserialization_thread_pool_thread_pool_queue_size>{{x .SmallQueueSize}}</prefixes_deserialization_thread_pool_thread_pool_queue_size>
  <max_iceberg_manifest_decode_thread_pool_size>16</max_iceberg_manifest_decode_thread_pool_size>
  <iceberg_manifest_decode_thread_pool_queue_size>16</iceberg_manifest_decode_thread_pool_queue_size>
  <ai_function_max_thread_pool_size>16</ai_function_max_thread_pool_size>
  <ai_function_thread_pool_queue_size>16</ai_function_thread_pool_queue_size>
  <!-- Bound startup and cleanup part-loading thread spikes on populated disks. -->
  <max_active_parts_loading_thread_pool_size>{{x .PartsLoadThreads}}</max_active_parts_loading_thread_pool_size>
  <max_outdated_parts_loading_thread_pool_size>{{x .OutdatedLoadThreads}}</max_outdated_parts_loading_thread_pool_size>
  <max_parts_cleaning_thread_pool_size>{{x .PartsLoadThreads}}</max_parts_cleaning_thread_pool_size>
  <!-- WireLog batches inserts in Go (async_insert=0), so disable the 16-thread
       async insert pool. -->
  <async_insert_threads>0</async_insert_threads>
  <background_pool_size>{{x .BackgroundPoolSize}}</background_pool_size>
  <background_merges_mutations_concurrency_ratio>{{x .BackgroundConcurrencyRatio}}</background_merges_mutations_concurrency_ratio>
  <!-- Start each background schedule pool with one thread and grow lazily. -->
  <background_schedule_pool_initial_size>1</background_schedule_pool_initial_size>
  <background_schedule_pool_size>8</background_schedule_pool_size>
  <background_common_pool_size>4</background_common_pool_size>
  <background_fetches_pool_size>1</background_fetches_pool_size>
  <background_move_pool_size>1</background_move_pool_size>
  <background_buffer_flush_schedule_pool_size>1</background_buffer_flush_schedule_pool_size>
  <background_message_broker_schedule_pool_size>1</background_message_broker_schedule_pool_size>
  <background_distributed_schedule_pool_size>1</background_distributed_schedule_pool_size>
  <!-- At 1, background_schedule_pool_max_parallel_tasks_per_type_ratio (0.8) warns
       about pausing streaming tasks; with initial_size=1, 2 still keeps 1 thread idle. -->
  <background_streaming_schedule_pool_size>2</background_streaming_schedule_pool_size>
  <!-- With dirty_decay_ms=0 and muzzy_decay_ms=0, pages purge synchronously on
       free, so jemalloc's background purge threads stay idle. On small limits,
       skip dedicated MergeTree/cache arenas whose empty slabs waste ~5-10 MiB. -->
  <jemalloc_enable_background_threads>0</jemalloc_enable_background_threads>
  <jemalloc_merge_tree_arenas>{{x .SeparateArenas}}</jemalloc_merge_tree_arenas>
  <use_separate_cache_arena>{{x .SeparateArenas}}</use_separate_cache_arena>
  <!-- WireLog sets max_server_memory_usage explicitly and has no trace_log. -->
  <cgroups_memory_usage_observer_wait_time>0</cgroups_memory_usage_observer_wait_time>
  <global_profiler_cpu_time_period_ns>0</global_profiler_cpu_time_period_ns>
  <global_profiler_real_time_period_ns>0</global_profiler_real_time_period_ns>
  <!-- When the small pool is busy, the scheduler sleeps before it looks again. By
       default that is up to a second, for each part of a table that a deletion
       copies: a table has one for every month. -->
  <background_processing_pool_thread_sleep_seconds_if_nothing_to_do>0.001</background_processing_pool_thread_sleep_seconds_if_nothing_to_do>
  <background_processing_pool_thread_sleep_seconds_random_part>0.001</background_processing_pool_thread_sleep_seconds_random_part>
  <background_processing_pool_task_sleep_seconds_when_no_work_random_part>0.001</background_processing_pool_task_sleep_seconds_when_no_work_random_part>
  <merge_tree>
    <number_of_free_entries_in_pool_to_execute_mutation>{{x .FreePoolEntries}}</number_of_free_entries_in_pool_to_execute_mutation>
    <number_of_free_entries_in_pool_to_lower_max_size_of_merge>{{x .FreePoolEntries}}</number_of_free_entries_in_pool_to_lower_max_size_of_merge>
    <number_of_free_entries_in_pool_to_execute_optimize_entire_partition>{{x .FreePoolEntries}}</number_of_free_entries_in_pool_to_execute_optimize_entire_partition>
    <!-- Wide parts switch from Compact at 10 MiB (~30k rows), while the default
         Vertical threshold is 131k rows. Horizontal merges of 44-column Wide parts
         open ~100+ streams at once (~300 MiB/merge). Vertical merges write one
         column at a time (~20 MiB/merge). -->
    <vertical_merge_algorithm_min_rows_to_activate>1</vertical_merge_algorithm_min_rows_to_activate>
    <vertical_merge_algorithm_min_columns_to_activate>1</vertical_merge_algorithm_min_columns_to_activate>
    <max_compress_block_size>{{x .MaxCompressBlockSize}}</max_compress_block_size>
    <merge_max_block_size>{{x .MergeMaxBlockSize}}</merge_max_block_size>
    <merge_max_block_size_bytes>{{x .MergeMaxBlockSizeBytes}}</merge_max_block_size_bytes>
    <max_merge_delayed_streams_for_parallel_write>{{x .MaxMergeDelayedStreams}}</max_merge_delayed_streams_for_parallel_write>
    <max_parts_to_merge_at_once>{{x .MaxPartsToMergeAtOnce}}</max_parts_to_merge_at_once>
    <parts_to_delay_insert>{{x .PartsToDelayInsert}}</parts_to_delay_insert>
    <parts_to_throw_insert>{{x .PartsToThrowInsert}}</parts_to_throw_insert>
    <!-- A deletion replaces every part of its table, and a merge the parts it read.
         The replaced ones stay in memory. ClickHouse keeps them for 8 minutes, in
         case a power failure loses what took their place, and may look for them only
         every 5 minutes. 15 seconds are enough here, because WireLog syncs the disk
         more often (syncEvery). ClickHouse could sync by itself, but does it for one
         file after another: with a slow disk, one deletion took 6 minutes. -->
    <old_parts_lifetime>15</old_parts_lifetime>
    <cleanup_delay_period>1</cleanup_delay_period>
    <cleanup_delay_period_random_add>0</cleanup_delay_period_random_add>
    <max_cleanup_delay_period>5</max_cleanup_delay_period>
    <!-- Finished deletions stay in memory too, with the users and devices they name. -->
    <finished_mutations_to_keep>20</finished_mutations_to_keep>
  </merge_tree>

  <!-- Default reserved_size_rows (8192) pre-allocates ~16 MiB at startup and
       re-allocates it on every flush. -->
  <query_log>
    <database>system</database><table>query_log</table>
    <flush_interval_milliseconds>7500</flush_interval_milliseconds>
    <reserved_size_rows>64</reserved_size_rows>
    <buffer_size_rows_flush_threshold>1024</buffer_size_rows_flush_threshold>
    <max_size_rows>8192</max_size_rows>
    <ttl>event_date + INTERVAL 7 DAY DELETE</ttl>
  </query_log>

  <openSSL>
    <client>
      <loadDefaultCAFile>true</loadDefaultCAFile>
      <verificationMode>strict</verificationMode>
      <extendedVerification>true</extendedVerification>
      <disableProtocols>sslv2,sslv3,tlsv1,tlsv1_1</disableProtocols>
      <invalidCertificateHandler><name>RejectCertificateHandler</name></invalidCertificateHandler>
    </client>
  </openSSL>

  <!-- The only place on any network that ClickHouse may talk to. Without a bucket
       there is none. -->
  <remote_url_allow_hosts>{{with .BucketHost}}<host>{{x .}}</host>{{end}}</remote_url_allow_hosts>

  <shutdown_wait_unfinished>5</shutdown_wait_unfinished>
  <shutdown_wait_backups_and_restores>0</shutdown_wait_backups_and_restores>
{{- with .Bucket}}
  <s3>
    <wirelog><endpoint>{{x .URL}}</endpoint><region>{{x .Region}}</region></wirelog>
    <use_environment_credentials>0</use_environment_credentials>
  </s3>
  <named_collections>
    <{{$.Collection}}>
      <url>{{x .URL}}</url>
      <access_key_id>{{x .KeyID}}</access_key_id>
      <secret_access_key>{{x .KeySecret}}</secret_access_key>
    </{{$.Collection}}>
  </named_collections>
{{- end}}
</clickhouse>
`))

// The query user runs SQL compiled from user input. It can read the WireLog
// database and nothing else, and only the settings the server sends with a
// query can change, within bounds.
//
//nolint:gochecknoglobals // constant after initialization
var usersTemplate = template.Must(template.New("users.xml").Funcs(templateFuncs).Parse(`<clickhouse>
  <profiles>
    <default>
      <max_memory_usage>{{x .MainMemory}}</max_memory_usage>
      <!-- WireLog collects events into batches itself. Without this every small
           insert would wait for ClickHouse to do it once more. -->
      <async_insert>0</async_insert>
      <!-- The default is one per core, which multiplies an insert's memory. -->
      <max_insert_threads>1</max_insert_threads>
      <!-- Default squashing buffers up to ~1M rows / 256 MiB before writing a block,
           which exceeds small memory limits on bulk INSERT ... SELECT. -->
      <max_block_size>{{x .DefaultMaxBlockSize}}</max_block_size>
      <min_insert_block_size_rows>{{x .MinInsertBlockSizeRows}}</min_insert_block_size_rows>
      <min_insert_block_size_bytes>{{x .MinInsertBlockSizeBytes}}</min_insert_block_size_bytes>
      <max_insert_block_size>{{x .MaxInsertBlockSize}}</max_insert_block_size>
      <!-- 26.1 lost a join condition when it reordered joins, and counted rows twice. -->
      <query_plan_optimize_join_order_limit>0</query_plan_optimize_join_order_limit>
      <!-- The default is one per core, so memory use would grow with the host. -->
      <max_threads>{{x .QueryThreads}}</max_threads>
      <max_final_threads>{{x .QueryFinalThreads}}</max_final_threads>
      <optimize_aggregation_in_order>1</optimize_aggregation_in_order>
      <backup_threads>{{x .BackupThreads}}</backup_threads>
      <restore_threads>{{x .RestoreThreads}}</restore_threads>
      <max_download_threads>{{x .DownloadThreads}}</max_download_threads>
      <!-- Smaller S3 upload buffers keep backup memory bounded at 512 MB. -->
      <s3_min_upload_part_size>{{x .S3MinUploadPartSize}}</s3_min_upload_part_size>
      <s3_max_single_part_upload_size>{{x .S3MaxSinglePartUploadSize}}</s3_max_single_part_upload_size>
      <s3_max_inflight_parts_for_one_file>{{x .S3MaxInflightParts}}</s3_max_inflight_parts_for_one_file>
      <s3_allow_parallel_part_upload>{{x .S3ParallelPartUpload}}</s3_allow_parallel_part_upload>
      <backup_restore_s3_retry_attempts>10</backup_restore_s3_retry_attempts>
      <s3_retry_attempts>10</s3_retry_attempts>
      <s3_max_redirects>0</s3_max_redirects>
    </default>
    <query>
      <readonly>1</readonly>
      <max_memory_usage>{{x .QueryMemory}}</max_memory_usage>
      <!-- For all queries together, so that inserts keep their share. -->
      <max_memory_usage_for_user>{{x .QueriesMemory}}</max_memory_usage_for_user>
      <max_concurrent_queries_for_user>16</max_concurrent_queries_for_user>
      <!-- Long lists of user IDs. internal/query refuses more. -->
      <max_query_size>2097152</max_query_size>
      <!-- WireLog asks for 10,000 rows at most and holds the result in memory. -->
      <max_result_rows>20000</max_result_rows>
      <max_result_bytes>33554432</max_result_bytes>
      <result_overflow_mode>throw</result_overflow_mode>
      <query_plan_optimize_join_order_limit>0</query_plan_optimize_join_order_limit>
      <max_threads>{{x .QueryThreads}}</max_threads>
      <max_final_threads>{{x .QueryFinalThreads}}</max_final_threads>
      <max_block_size>{{x .DefaultMaxBlockSize}}</max_block_size>
      <!-- Stream aggregations whose GROUP BY matches the table ORDER BY (e.g. sessions_agg). -->
      <optimize_aggregation_in_order>1</optimize_aggregation_in_order>
      <!-- Spill large GROUP BY, ORDER BY, and JOIN states to tmp_path before hitting the memory cap. -->
      <group_by_two_level_threshold_bytes>{{x .TwoLevelGroupByBytes}}</group_by_two_level_threshold_bytes>
      <max_bytes_before_external_group_by>{{x .ExternalGroupByBytes}}</max_bytes_before_external_group_by>
      <max_bytes_before_external_sort>{{x .ExternalSortBytes}}</max_bytes_before_external_sort>
      <prefer_external_sort_block_bytes>{{x .PreferExtSortBlockBytes}}</prefer_external_sort_block_bytes>
      <min_external_sort_block_bytes>{{x .MinExtSortBlockBytes}}</min_external_sort_block_bytes>
      <join_algorithm>direct,grace_hash,hash</join_algorithm>
      <max_bytes_in_join>{{x .JoinMaxBytes}}</max_bytes_in_join>
      <!-- Enable WITH ... AS MATERIALIZED for low-memory deduplicated Map scans. -->
      <enable_materialized_cte>1</enable_materialized_cte>
      <max_execution_time>60</max_execution_time>
      <constraints>
        <max_execution_time><min>1</min><max>60</max><changeable_in_readonly/></max_execution_time>
        <use_skip_indexes_if_final><changeable_in_readonly/></use_skip_indexes_if_final>
      </constraints>
    </query>
  </profiles>
  <quotas><default/></quotas>
  <users>
    <{{.MainUser}}>
      <password_sha256_hex>{{x .MainHash}}</password_sha256_hex>
      <networks><ip>127.0.0.1</ip></networks>
      <profile>default</profile><quota>default</quota>
      <named_collection_control>1</named_collection_control>
    </{{.MainUser}}>
    <{{.QueryUser}}>
      <password_sha256_hex>{{x .QueryHash}}</password_sha256_hex>
      <networks><ip>127.0.0.1</ip></networks>
      <profile>query</profile><quota>default</quota>
      <grants><query>GRANT SELECT ON {{.Database}}.*</query></grants>
    </{{.QueryUser}}>
  </users>
</clickhouse>
`))

func scaleInt(memoryMB, small, medium, large int) int {
	switch {
	case memoryMB < smallMemoryMB:
		return small
	case memoryMB < mediumMemoryMB:
		return medium
	default:
		return large
	}
}

func writeConfig(runDir string, cfg *Config, port int, mainPassword, queryPassword string) (string, error) {
	total := int64(cfg.MemoryMB) * bytesPerMB
	markCache := min(int64(maxMarkCacheMB*bytesPerMB), total/markCacheShare)
	conditionCache := min(int64(maxConditionCacheMB*bytesPerMB), total/conditionCacheShare)
	compiledCache := min(int64(maxCompiledCacheMB*bytesPerMB), total/compiledCacheShare)
	small := cfg.MemoryMB <= smallMemoryMB
	maxFreeThreads, ioQueue, smallQueue, partsLoad, outdatedLoad, separateArenas := 32, 1024, 256, 16, 8, 1
	if small {
		maxFreeThreads, ioQueue, smallQueue, partsLoad, outdatedLoad, separateArenas = 16, 256, 100, 4, 2, 0
	}
	configPath := filepath.Join(runDir, "config.xml")
	bucketHost, err := cfg.Bucket.hostPort()
	if err != nil {
		return "", err
	}
	threads := scaleInt(cfg.MemoryMB, 1, 2, 4)
	transferThreads := scaleInt(cfg.MemoryMB, 1, 2, 4)
	parallelUpload := 1
	if cfg.MemoryMB < smallMemoryMB {
		parallelUpload = 0
	}
	spillBudget := total / spillBudgetShare
	values := &configValues{
		BucketHost:                bucketHost,
		Bucket:                    cfg.Bucket,
		DataDir:                   cfg.DataDir,
		UsersPath:                 filepath.Join(runDir, "users.xml"),
		Database:                  Database,
		Collection:                BucketCollection,
		MainUser:                  mainUser,
		QueryUser:                 queryUser,
		MainHash:                  hexHash(mainPassword),
		QueryHash:                 hexHash(queryPassword),
		Port:                      port,
		ServerMemory:              total,
		MainMemory:                total / 100 * mainMemoryPercent,
		QueryMemory:               total / 100 * queryMemoryPercent,
		QueriesMemory:             total / 100 * queriesMemoryPercent,
		MergesMemory:              total / 100 * mergesMemoryPercent,
		TempDisk:                  total * tempDiskShare,
		MarkCache:                 markCache,
		IndexCache:                markCache / 2,
		ConditionCache:            conditionCache,
		CompiledCache:             compiledCache,
		MaxFreeThreads:            maxFreeThreads,
		IOQueueSize:               ioQueue,
		SmallQueueSize:            smallQueue,
		PartsLoadThreads:          partsLoad,
		OutdatedLoadThreads:       outdatedLoad,
		SeparateArenas:            separateArenas,
		QueryThreads:              threads,
		QueryFinalThreads:         threads,
		ExternalGroupByBytes:      spillBudget,
		TwoLevelGroupByBytes:      min(int64(twoLevelGroupByMaxBytes), total/twoLevelGroupByShare),
		ExternalSortBytes:         spillBudget,
		PreferExtSortBlockBytes:   min(int64(prefExtSortBlockMax), total/prefExtSortBlockShare),
		MinExtSortBlockBytes:      min(int64(minExtSortBlockMaxBytes), total/minExtSortBlockShare),
		JoinMaxBytes:              spillBudget,
		BackupThreads:             transferThreads,
		RestoreThreads:            transferThreads,
		DownloadThreads:           transferThreads,
		S3MinUploadPartSize:       int64(scaleInt(cfg.MemoryMB, 5, 8, 16)) * bytesPerMB,
		S3MaxSinglePartUploadSize: int64(scaleInt(cfg.MemoryMB, 5, 16, 32)) * bytesPerMB,
		S3MaxInflightParts:        scaleInt(cfg.MemoryMB, 2, 4, 20),
		S3ParallelPartUpload:      parallelUpload,
	}
	applyMergeAndInsertLimits(values, cfg.MemoryMB)
	err = render(serverTemplate, configPath, values)
	if err != nil {
		return "", err
	}
	err = render(usersTemplate, values.UsersPath, values)
	if err != nil {
		return "", err
	}
	return configPath, nil
}

func render(tmpl *template.Template, path string, values *configValues) error {
	var out bytes.Buffer
	err := tmpl.Execute(&out, values)
	if err != nil {
		return fmt.Errorf("render %s: %w", tmpl.Name(), err)
	}
	err = os.WriteFile(path, out.Bytes(), privateFile)
	if err != nil {
		return fmt.Errorf("write ClickHouse %s: %w", tmpl.Name(), err)
	}
	return nil
}

func hexHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func dsn(user, password string, port int) string {
	return "clickhouse://" + user + ":" + password + "@127.0.0.1:" + strconv.Itoa(port) + "/" + Database
}

// applyMergeAndInsertLimits scales ClickHouse merge concurrency, block sizes,
// part thresholds, and INSERT ... SELECT block squashing by MemoryMB so small
// instances avoid OOMs without throttling large (>= 2 GB) installs.
func applyMergeAndInsertLimits(v *configValues, memoryMB int) {
	switch {
	case memoryMB < smallMemoryMB:
		v.BackgroundPoolSize = 1
		v.BackgroundConcurrencyRatio = 1
		v.FreePoolEntries = 0
		v.MaxCompressBlockSize = 128 << 10
		v.MergeMaxBlockSize = 512
		v.MergeMaxBlockSizeBytes = 512 << 10
		v.MaxMergeDelayedStreams = 2
		v.MaxPartsToMergeAtOnce = 6
		v.PartsToDelayInsert = 150
		v.PartsToThrowInsert = 300
		v.DefaultMaxBlockSize = 8192
		v.MinInsertBlockSizeRows = 8192
		v.MinInsertBlockSizeBytes = 8 << 20
		v.MaxInsertBlockSize = 8192
	case memoryMB < mediumMemoryMB:
		v.BackgroundPoolSize = 2
		v.BackgroundConcurrencyRatio = 2
		v.FreePoolEntries = 2
		v.MaxCompressBlockSize = 256 << 10
		v.MergeMaxBlockSize = 4096
		v.MergeMaxBlockSizeBytes = 2 << 20
		v.MaxMergeDelayedStreams = 8
		v.MaxPartsToMergeAtOnce = 10
		v.PartsToDelayInsert = 300
		v.PartsToThrowInsert = 600
		v.DefaultMaxBlockSize = 16_384
		v.MinInsertBlockSizeRows = 16_384
		v.MinInsertBlockSizeBytes = 16 << 20
		v.MaxInsertBlockSize = 16_384
	default:
		v.BackgroundPoolSize = 2
		v.BackgroundConcurrencyRatio = 2
		v.FreePoolEntries = 2
		v.MaxCompressBlockSize = 0
		v.MergeMaxBlockSize = 8192
		v.MergeMaxBlockSizeBytes = 10 << 20
		v.MaxMergeDelayedStreams = 40
		v.MaxPartsToMergeAtOnce = 100
		v.PartsToDelayInsert = 1000
		v.PartsToThrowInsert = 3000
		v.DefaultMaxBlockSize = 65_409
		v.MinInsertBlockSizeRows = 1_048_449
		v.MinInsertBlockSizeBytes = 268_402_944
		v.MaxInsertBlockSize = 1_048_449
	}
}
