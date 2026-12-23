import runpy
from pathlib import Path
from types import SimpleNamespace
from unittest import TestCase, main
from unittest.mock import patch

check = runpy.run_path(str(Path(__file__).with_name("check-writer")))["check"]
args = SimpleNamespace(backend="one", reference="two", chain="fixture", interval=0, lag=2)


class WriterAdmission(TestCase):
    def test_progress(self):
        with patch.dict(check.__globals__, status=lambda *_: next(values)):
            values = iter([("a", 20), ("a", 21), ("b", 22)])
            check(args)

    def test_exclude(self):
        for current, other in [(("a", 20), ("b", 20)), (("a", 21), ("b", 24)),
                               (("c", 21), ("b", 21)), (("a", 21), ("a", 21))]:
            values = iter([("a", 20), current, other])
            with patch.dict(check.__globals__, status=lambda *_: next(values)), self.assertRaises(ValueError):
                check(args)


if __name__ == "__main__":
    main()
