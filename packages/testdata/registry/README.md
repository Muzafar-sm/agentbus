# Test registry

Packages named `test_*` are made up for the tests.

Every other package is a copy of the one in StaysUp/agentbus-registry, so the
tests read what a release ships. `tools/pack-registry.sh` compares each copy
with the registry it reads, and stops the release and the dry run when they
differ. To change a package on purpose, change it in the registry, then copy
the file here.
