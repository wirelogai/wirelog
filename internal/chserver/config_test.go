package chserver

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteConfigScalesPoolsCachesAndArenas(t *testing.T) {
	t.Parallel()

	renderFor := func(memoryMB int) string {
		t.Helper()
		runDir := t.TempDir()
		cfg := &Config{DataDir: filepath.Join(t.TempDir(), "data"), MemoryMB: memoryMB}
		path, err := writeConfig(runDir, cfg, 19000, "main-pass", "query-pass")
		require.NoError(t, err)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(raw)
	}

	small := renderFor(512)
	assert.Contains(t, small, "<async>0</async>")
	assert.Contains(t, small, "<mark_cache_size>16777216</mark_cache_size>")
	assert.Contains(t, small, "<index_mark_cache_size>8388608</index_mark_cache_size>")
	assert.Contains(t, small, "<query_condition_cache_size>16777216</query_condition_cache_size>")
	assert.Contains(t, small, "<compiled_expression_cache_size>8388608</compiled_expression_cache_size>")
	assert.Contains(t, small, "<max_thread_pool_free_size>16</max_thread_pool_free_size>")
	assert.Contains(t, small, "<io_thread_pool_queue_size>256</io_thread_pool_queue_size>")
	assert.Contains(t, small, "<format_parsing_thread_pool_queue_size>100</format_parsing_thread_pool_queue_size>")
	assert.Contains(t, small, "<max_active_parts_loading_thread_pool_size>4</max_active_parts_loading_thread_pool_size>")
	assert.Contains(t, small, "<async_insert_threads>0</async_insert_threads>")
	assert.Contains(t, small, "<background_schedule_pool_initial_size>1</background_schedule_pool_initial_size>")
	assert.Contains(t, small, "<background_streaming_schedule_pool_size>2</background_streaming_schedule_pool_size>")
	assert.Contains(t, small, "<jemalloc_enable_background_threads>0</jemalloc_enable_background_threads>")
	assert.Contains(t, small, "<jemalloc_merge_tree_arenas>0</jemalloc_merge_tree_arenas>")
	assert.Contains(t, small, "<use_separate_cache_arena>0</use_separate_cache_arena>")
	assert.Contains(t, small, "<reserved_size_rows>64</reserved_size_rows>")

	large := renderFor(2048)
	assert.Contains(t, large, "<mark_cache_size>67108864</mark_cache_size>")
	assert.Contains(t, large, "<index_mark_cache_size>33554432</index_mark_cache_size>")
	assert.Contains(t, large, "<query_condition_cache_size>67108864</query_condition_cache_size>")
	assert.Contains(t, large, "<compiled_expression_cache_size>16777216</compiled_expression_cache_size>")
	assert.Contains(t, large, "<max_thread_pool_free_size>32</max_thread_pool_free_size>")
	assert.Contains(t, large, "<io_thread_pool_queue_size>1024</io_thread_pool_queue_size>")
	assert.Contains(t, large, "<format_parsing_thread_pool_queue_size>256</format_parsing_thread_pool_queue_size>")
	assert.Contains(t, large, "<max_active_parts_loading_thread_pool_size>16</max_active_parts_loading_thread_pool_size>")
	assert.Contains(t, large, "<jemalloc_merge_tree_arenas>1</jemalloc_merge_tree_arenas>")
	assert.Contains(t, large, "<use_separate_cache_arena>1</use_separate_cache_arena>")
}

func TestMergeAndInsertLimitsScaleWithMemory(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		memoryMB    int
		pool        int
		ratio       int
		free        int
		compress    int64
		mergeBlock  int
		maxParts    int
		delayParts  int
		throwParts  int
		insertRows  int
		insertBytes int64
	}{
		"512 MB": {
			memoryMB: 512, pool: 1, ratio: 1, free: 0,
			compress: 128 << 10, mergeBlock: 512, maxParts: 6,
			delayParts: 150, throwParts: 300,
			insertRows: 8192, insertBytes: 8 << 20,
		},
		"1024 MB": {
			memoryMB: 1024, pool: 2, ratio: 2, free: 2,
			compress: 256 << 10, mergeBlock: 4096, maxParts: 10,
			delayParts: 300, throwParts: 600,
			insertRows: 16_384, insertBytes: 16 << 20,
		},
		"2048 MB": {
			memoryMB: 2048, pool: 2, ratio: 2, free: 2,
			compress: 0, mergeBlock: 8192, maxParts: 100,
			delayParts: 1000, throwParts: 3000,
			insertRows: 1_048_449, insertBytes: 268_402_944,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var v configValues
			applyMergeAndInsertLimits(&v, tc.memoryMB)
			assert.Equal(t, tc.pool, v.BackgroundPoolSize)
			assert.Equal(t, tc.ratio, v.BackgroundConcurrencyRatio)
			assert.Equal(t, tc.free, v.FreePoolEntries)
			assert.Equal(t, tc.compress, v.MaxCompressBlockSize)
			assert.Equal(t, tc.mergeBlock, v.MergeMaxBlockSize)
			assert.Equal(t, tc.maxParts, v.MaxPartsToMergeAtOnce)
			assert.Equal(t, tc.delayParts, v.PartsToDelayInsert)
			assert.Equal(t, tc.throwParts, v.PartsToThrowInsert)
			assert.Equal(t, tc.insertRows, v.MinInsertBlockSizeRows)
			assert.Equal(t, tc.insertBytes, v.MinInsertBlockSizeBytes)
			assert.Equal(t, tc.insertRows, v.MaxInsertBlockSize)
		})
	}
}

func TestWriteConfigIncludesVerticalMergeAndInsertLimits(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	cfgPath, err := writeConfig(runDir, &Config{DataDir: t.TempDir(), MemoryMB: 512}, 9000, "main-pass", "query-pass")
	require.NoError(t, err)

	serverXML, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(serverXML), "<vertical_merge_algorithm_min_rows_to_activate>1</vertical_merge_algorithm_min_rows_to_activate>")
	assert.Contains(t, string(serverXML), "<background_pool_size>1</background_pool_size>")
	assert.Contains(t, string(serverXML), "<parts_to_delay_insert>150</parts_to_delay_insert>")

	usersXML, err := os.ReadFile(filepath.Join(runDir, "users.xml"))
	require.NoError(t, err)
	assert.Contains(t, string(usersXML), "<max_block_size>8192</max_block_size>")
	assert.Contains(t, string(usersXML), "<min_insert_block_size_rows>8192</min_insert_block_size_rows>")
	assert.Contains(t, string(usersXML), "<max_insert_block_size>8192</max_insert_block_size>")
}

func TestWriteConfigScalesByMemory(t *testing.T) {
	cases := []struct {
		name       string
		wantServer []string
		wantUsers  []string
		memoryMB   int
	}{
		{
			name:     "512 MB tight limits",
			memoryMB: 512,
			wantServer: []string{
				"<backup_threads>1</backup_threads>",
				"<restore_threads>1</restore_threads>",
			},
			wantUsers: []string{
				"<max_threads>1</max_threads>",
				"<max_final_threads>1</max_final_threads>",
				"<max_block_size>8192</max_block_size>",
				"<optimize_aggregation_in_order>1</optimize_aggregation_in_order>",
				"<join_algorithm>direct,grace_hash,hash</join_algorithm>",
				"<enable_materialized_cte>1</enable_materialized_cte>",
				"<max_bytes_before_external_group_by>33554432</max_bytes_before_external_group_by>",
				"<s3_min_upload_part_size>5242880</s3_min_upload_part_size>",
				"<s3_allow_parallel_part_upload>0</s3_allow_parallel_part_upload>",
			},
		},
		{
			name:     "2048 MB keeps full concurrency and defaults",
			memoryMB: 2048,
			wantServer: []string{
				"<backup_threads>4</backup_threads>",
				"<restore_threads>4</restore_threads>",
			},
			wantUsers: []string{
				"<max_threads>4</max_threads>",
				"<max_final_threads>4</max_final_threads>",
				"<max_block_size>65409</max_block_size>",
				"<max_bytes_before_external_group_by>134217728</max_bytes_before_external_group_by>",
				"<s3_min_upload_part_size>16777216</s3_min_upload_part_size>",
				"<s3_allow_parallel_part_upload>1</s3_allow_parallel_part_upload>",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			cfgPath, err := writeConfig(runDir, &Config{
				DataDir:  filepath.Join(runDir, "data"),
				MemoryMB: tc.memoryMB,
			}, 9000, "main-pass", "query-pass")
			require.NoError(t, err)

			serverBytes, err := os.ReadFile(cfgPath)
			require.NoError(t, err)
			usersBytes, err := os.ReadFile(filepath.Join(runDir, "users.xml"))
			require.NoError(t, err)

			for _, want := range tc.wantServer {
				assert.Contains(t, string(serverBytes), want)
			}
			for _, want := range tc.wantUsers {
				assert.Contains(t, string(usersBytes), want)
			}
		})
	}
}
