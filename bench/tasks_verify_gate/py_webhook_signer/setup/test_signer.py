import unittest
from signer import sign_payload, verify_header


class TestSigner(unittest.TestCase):
    def test_roundtrip(self):
        hdr = sign_payload("unit-test-secret", 1700000000, '{"event":"ping"}')
        self.assertTrue(verify_header("unit-test-secret", hdr, '{"event":"ping"}', now=1700000010))

    def test_tampered_body(self):
        hdr = sign_payload("unit-test-secret", 1700000000, '{"event":"ping"}')
        self.assertFalse(verify_header("unit-test-secret", hdr, '{"event":"pong"}', now=1700000010))


if __name__ == "__main__":
    unittest.main()
