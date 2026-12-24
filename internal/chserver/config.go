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
	tempDiskShare  = 4
	maxMarkCacheMB = 128
	markCacheShare = 16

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
	Bucket        *Bucket
	BucketHost    string
	DataDir       string
	UsersPath     string
	Database      string
	Collection    string
	MainUser      string
	QueryUser     string
	MainHash      string
	QueryHash     string
	Port          int
	ServerMemory  int64
	MainMemory    int64
	QueryMemory   int64
	QueriesMemory int64
	MergesMemory  int64
	TempDisk      int64
	MarkCache     int64
	IndexCache    int64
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
       Here it would add its text and a long stack trace to the container's log. -->
  <logger>
    <level>warning</level><console>1</console>
    <levels><executeQuery>none</executeQuery><TCPHandler>none</TCPHandler></levels>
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
  <compiled_expression_cache_size>16777216</compiled_expression_cache_size>
  <query_cache><max_size_in_bytes>0</max_size_in_bytes></query_cache>
  <!-- Dumps would hold events and the bucket's secret, and fill the volume. -->
  <core_dump><size_limit>0</size_limit></core_dump>
  <max_concurrent_queries>50</max_concurrent_queries>
  <background_pool_size>2</background_pool_size>
  <background_merges_mutations_concurrency_ratio>2</background_merges_mutations_concurrency_ratio>
  <background_schedule_pool_size>8</background_schedule_pool_size>
  <background_common_pool_size>4</background_common_pool_size>
  <background_fetches_pool_size>1</background_fetches_pool_size>
  <background_move_pool_size>1</background_move_pool_size>
  <background_buffer_flush_schedule_pool_size>1</background_buffer_flush_schedule_pool_size>
  <background_message_broker_schedule_pool_size>1</background_message_broker_schedule_pool_size>
  <background_distributed_schedule_pool_size>1</background_distributed_schedule_pool_size>
  <!-- When the small pool is busy, the scheduler sleeps before it looks again. By
       default that is up to a second, for each part of a table that a deletion
       copies: a table has one for every month. -->
  <background_processing_pool_thread_sleep_seconds_if_nothing_to_do>0.001</background_processing_pool_thread_sleep_seconds_if_nothing_to_do>
  <background_processing_pool_thread_sleep_seconds_random_part>0.001</background_processing_pool_thread_sleep_seconds_random_part>
  <background_processing_pool_task_sleep_seconds_when_no_work_random_part>0.001</background_processing_pool_task_sleep_seconds_when_no_work_random_part>
  <merge_tree>
    <number_of_free_entries_in_pool_to_execute_mutation>2</number_of_free_entries_in_pool_to_execute_mutation>
    <number_of_free_entries_in_pool_to_lower_max_size_of_merge>2</number_of_free_entries_in_pool_to_lower_max_size_of_merge>
    <number_of_free_entries_in_pool_to_execute_optimize_entire_partition>2</number_of_free_entries_in_pool_to_execute_optimize_entire_partition>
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

  <query_log>
    <database>system</database><table>query_log</table>
    <flush_interval_milliseconds>7500</flush_interval_milliseconds>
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
      <!-- 26.1 lost a join condition when it reordered joins, and counted rows twice. -->
      <query_plan_optimize_join_order_limit>0</query_plan_optimize_join_order_limit>
      <!-- The default is one per core, so memory use would grow with the host. -->
      <max_threads>4</max_threads>
      <backup_threads>4</backup_threads>
      <restore_threads>4</restore_threads>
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
      <max_threads>4</max_threads>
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

func writeConfig(runDir string, cfg *Config, port int, mainPassword, queryPassword string) (string, error) {
	total := int64(cfg.MemoryMB) * bytesPerMB
	cache := min(int64(maxMarkCacheMB*bytesPerMB), total/markCacheShare)
	configPath := filepath.Join(runDir, "config.xml")
	bucketHost, err := cfg.Bucket.hostPort()
	if err != nil {
		return "", err
	}
	values := &configValues{
		BucketHost:    bucketHost,
		Bucket:        cfg.Bucket,
		DataDir:       cfg.DataDir,
		UsersPath:     filepath.Join(runDir, "users.xml"),
		Database:      Database,
		Collection:    BucketCollection,
		MainUser:      mainUser,
		QueryUser:     queryUser,
		MainHash:      hexHash(mainPassword),
		QueryHash:     hexHash(queryPassword),
		Port:          port,
		ServerMemory:  total,
		MainMemory:    total / 100 * mainMemoryPercent,
		QueryMemory:   total / 100 * queryMemoryPercent,
		QueriesMemory: total / 100 * queriesMemoryPercent,
		MergesMemory:  total / 100 * mergesMemoryPercent,
		TempDisk:      total * tempDiskShare,
		MarkCache:     cache,
		IndexCache:    cache / 2,
	}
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
