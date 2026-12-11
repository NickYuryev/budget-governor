from unittest import mock

from app.auth import keys


def test_verify_key_cached_runs_bcrypt_once_per_key_and_hash():
    raw = keys.generate_api_key()
    hashed = keys.hash_key(raw)
    with mock.patch.object(keys.bcrypt, "checkpw", wraps=keys.bcrypt.checkpw) as checkpw:
        assert keys.verify_key_cached(raw, hashed)
        assert keys.verify_key_cached(raw, hashed)
        assert checkpw.call_count == 1
        # A wrong key, or the same key against another stored hash, is still checked.
        assert not keys.verify_key_cached(raw + "x", hashed)
        assert not keys.verify_key_cached(raw, keys.hash_key("other"))
        assert checkpw.call_count == 3
