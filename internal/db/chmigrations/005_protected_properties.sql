-- Properties last written with a key that is kept secret. The public key, which
-- every visitor of a website can read, cannot change them.
ALTER TABLE user_profiles ADD COLUMN IF NOT EXISTS user_properties_protected Array(String) AFTER user_properties_null;
