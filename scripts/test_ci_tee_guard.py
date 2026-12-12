import unittest

from ci_tee_guard import violations


class TeeGuardTest(unittest.TestCase):
    def test_rejects_default_shell_and_disabled_pipefail(self):
        for step in (
            '      - name: Test\n        run: bash scripts/test-go.sh | tee test.log\n',
            '      - name: Test\n        shell: bash\n        run: |\n          set +o pipefail\n          go test ./... | tee test.log\n',
            '      - name: Test\n        shell: bash\n        run: go test ./... | tee test.log || true\n',
            '      - name: Test\n        shell: bash\n        run: |\n          set +e\n          go test ./... | tee test.log\n',
        ):
            with self.subTest(step=step):
                self.assertTrue(violations(step))

    def test_accepts_explicit_bash_and_checks_each_step(self):
        safe = '      - name: Test\n        shell: bash\n        run: go test ./... | tee test.log\n'
        self.assertFalse(violations(safe))
        self.assertTrue(violations(safe + '      - name: Lint\n        run: lint | tee lint.log\n'))

    def test_multiline_pipeline_is_checked(self):
        self.assertTrue(violations('      - name: Test\n        run: |\n          go test ./... |\n            tee test.log\n'))

    def test_unnamed_step_does_not_inherit_previous_shell(self):
        safe = '      - name: Safe\n        shell: bash\n        run: echo ok | tee safe.log\n'
        self.assertTrue(violations(safe + '      - run: go test ./... | tee test.log\n'))


if __name__ == '__main__':
    unittest.main()
