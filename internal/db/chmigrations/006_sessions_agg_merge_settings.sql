-- AggregatingMergeTree does not support Vertical merges, so every source part in a
-- sessions_agg merge keeps an Arena per AggregateFunction column (~35-40 MiB/part).
-- Capping max_parts_to_merge_at_once to 3 bounds sessions_agg merges to ~135 MiB
-- across both new and existing installs (the Simple merge selector requires >= 3).
ALTER TABLE sessions_agg MODIFY SETTING max_parts_to_merge_at_once = 3;
