{
  # keep-sorted start
  inputs,
  self,
  # keep-sorted end
  ...
}: {
  perSystem = {
    # keep-sorted start
    pkgs,
    upstreamPkgs,
    # keep-sorted end
    ...
  }: let
    inherit
      (builtins)
      # keep-sorted start
      attrNames
      fromJSON
      readDir
      readFile
      toJSON
      # keep-sorted end
      ;
    inherit
      (pkgs.lib)
      # keep-sorted start
      assertMsg
      concatMapStringsSep
      fileset
      filter
      hasInfix
      hasSuffix
      naturalSort
      # keep-sorted end
      ;
    inherit (pkgs) runCommand;

    homeManagerFailures = import ../../test/home-manager.nix {inherit inputs pkgs suitePackages;};

    suitePackages = self.packages.${pkgs.stdenv.hostPlatform.system};
    runtime = suitePackages.albedo-defaults;
    e2ePackage = runtime.withoutSuiteNotices;

    # Upstream's kernel test environment: its Python 3.15 with pytest, xdist
    # and hypothesis. Erlang is upstream's too.
    python = runtime.testPython;
    erlang = upstreamPkgs.beam.packages.erlang_29.erlang;

    # Which check runs each suite test file. A Python file in test/ that the
    # manifest does not name fails evaluation.
    manifest = let
      tests = fromJSON (readFile ../../test/manifest.json);
      files = filter (hasSuffix ".py") (attrNames (readDir ../../test));
      listed = filter (name: !(hasInfix "/" name)) (tests.e2e ++ tests.python ++ tests.properties ++ tests.dedicated ++ tests.support);
    in
      assert assertMsg (naturalSort files == naturalSort listed) "test/manifest.json must name every test/*.py exactly once"; tests;

    # The source holds exactly what the runner's prepare_source copies.
    e2eSuite = fileset.toSource {
      root = ../..;
      fileset = fileset.unions ([
          ../../scripts/albedo-monitor.py
          ../../test/fixtures
          ../../test/manifest.json
        ]
        ++ map (name: ../../test + "/${name}") (manifest.e2e ++ manifest.support));
    };
    # The test files find the scripts and sources beside them.
    suiteTree = fileset.toSource {
      root = ../..;
      fileset = fileset.unions [
        ../../scripts
        ../../src/server/apps/albedo/src/albedo/composition/prompt_docs.gleam
        ../../src/server/python
        ../../test
      ];
    };

    # Pinned upstream python with the suite overlay, as the server build
    # copies it to priv/python, without waiting for the package builds.
    pythonSources = "${runtime.source}/python";

    # Runs the manifest's files at once with what they read; logs print in
    # list order.
    pythonTests = name: tests:
      runCommand name {
        nativeBuildInputs = [
          # keep-sorted start
          erlang
          pkgs.git
          pkgs.nodejs
          pkgs.ripgrep
          pkgs.rtk
          pkgs.treefmt
          python
          # keep-sorted end
        ];
        # keep-sorted start
        ALBEDO_E2E_RUNNER = ../../scripts/test-e2e.py;
        ALBEDO_FFF_COMMAND = "${suitePackages.albedo-fff}/bin/albedo-fff";
        ALBEDO_FFF_ERLANG = ../../src/server/extensions/files/src/albedo_fff.erl;
        ALBEDO_FFF_SCRIPT = "${pythonSources}/albedo_fff.mjs";
        ALBEDO_FFF_SOURCE = pythonSources;
        ALBEDO_FORMATTER_SOURCE = pythonSources;
        ALBEDO_LINTER_SOURCE = pythonSources;
        ALBEDO_LSP_SOURCE = pythonSources;
        ALBEDO_MONITOR_SOURCE = ../../scripts/albedo-monitor.py;
        ALBEDO_OVERLAY_TREE = ../../scripts/overlay-tree.sh;
        ALBEDO_PYTHON_SOURCE = pythonSources;
        ALBEDO_PY_SOURCE = "${suiteTree}/src/server/python";
        ALBEDO_REMOTE_SOURCE = pythonSources;
        ALBEDO_RTK_SOURCE = pythonSources;
        ALBEDO_UPDATER = ../../scripts/update-upstream.py;
        ALBEDO_UPSTREAM_SOURCE = runtime.upstream;
        PROPTEST_FIND_READ_LINES = "1";
        PYTHONDONTWRITEBYTECODE = "1";
        PYTHONPATH = pythonSources;
        # keep-sorted end
      } ''
        source ${../run-parallel.sh}
        run_parallel ${concatMapStringsSep " " (test: "'python3 ${suiteTree}/test/${test} -v'") tests}
        touch $out
      '';
  in {
    checks.upstream-update =
      runCommand "albedo-upstream-update-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.git
          python
          # keep-sorted end
        ];
      } ''
        export PYTHONDONTWRITEBYTECODE=1
        export ALBEDO_UPDATER=${../../scripts/update-upstream.py}
        export ALBEDO_SUITE_SOURCE=${../..}
        python3 -m unittest discover -s ${../../test} -p upstream_update_test.py -v
        touch $out
      '';

    # Upstream's Gleam lint over the overlaid source. Suite tests sit beside
    # upstream's, so exports only they reach still count as used.
    checks.gleam-lint = let
      suiteTests = fileset.toSource {
        root = ../../test;
        fileset = fileset.fileFilter (file: file.hasExt "gleam" || file.hasExt "erl") ../../test;
      };
    in
      runCommand "albedo-gleam-lint" {nativeBuildInputs = [runtime.lint];} ''
        cp -r --no-preserve=mode ${runtime.source} source
        cp -r --no-preserve=mode ${suiteTests} source/apps/albedo/test/suite
        cd source
        set -o pipefail
        bash test/gleam-lint.sh 2>&1 | tee lint.log
        # glinter skips a file it cannot parse and still reports no issues.
        if grep -q "Failed to parse" lint.log; then exit 1; fi
        touch $out
      '';

    # overlay-tree.sh and its guard against trees inside the checkout.
    checks.overlay-tree =
      runCommand "albedo-overlay-tree-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.bash
          python
          # keep-sorted end
        ];
      } ''
        export PYTHONDONTWRITEBYTECODE=1
        export ALBEDO_OVERLAY_TREE=${../../scripts/overlay-tree.sh}
        python3 -m unittest discover -s ${../../test} -p 'overlay_tree*_test.py' -v
        touch $out
      '';

    checks.helpers = runCommand "albedo-helper-tests" {nativeBuildInputs = [python];} ''
      export PYTHONDONTWRITEBYTECODE=1
      export ALBEDO_SETTINGS_GUARD=${suitePackages.albedo-settings-guard}/bin/albedo-settings-guard
      export ALBEDO_MCP_LAUNCHER=${suitePackages.albedo-mcp-launcher}/bin/albedo-mcp-launcher
      python3 -m unittest discover -s ${../../test} -p helpers_test.py -v
      touch $out
    '';

    checks.home-manager =
      if homeManagerFailures != []
      then throw "Home Manager cases failed: ${toJSON homeManagerFailures}"
      else
        runCommand "albedo-home-manager-tests" {} ''
          touch $out
        '';

    # The suite's own E2E cases in one runner, each scenario with a private
    # daemon. Loopback SSH cases install the remote kernel offline with uv.
    checks.e2e =
      runCommand "albedo-e2e-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          python
          upstreamPkgs.uv
          # keep-sorted end
        ];
      } ''
        export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
        export UV_TEST_WHEELS=${runtime.uvTestWheels}
        python3 ${../../scripts/test-e2e.py} --source ${runtime.source} --suite ${e2eSuite} --package ${e2ePackage} --jobs 6 ${concatMapStringsSep " " (name: "--case ${name}") manifest.e2e}
        touch $out
      '';

    checks.session-cost = runCommand "albedo-session-cost-tests" {nativeBuildInputs = [erlang];} ''
      cp ${../../src/server/apps/albedo/src/albedo/usage/albedo_session_cost.erl} albedo_session_cost.erl
      cp ${../../test/session_cost_tests.erl} session_cost_tests.erl
      erlc -Werror -o . *.erl
      erl +S 2:2 -noshell -pa . -eval 'session_cost_tests:run(), halt().'
      touch $out
    '';

    checks.package-licenses = assert pkgs.lib.all (package: pkgs.lib.licenses.toSPDX package.meta.license == "AGPL-3.0-only WITH Classpath-exception-2.0") [
      # keep-sorted start
      runtime
      runtime.client
      runtime.render
      runtime.server
      suitePackages.albedo-patched
      suitePackages.albedo-patched.client
      # keep-sorted end
    ];
    assert pkgs.lib.licenses.toSPDX suitePackages.albedo-fff.meta.license == "(AGPL-3.0-only WITH Classpath-exception-2.0) AND MIT";
      runCommand "albedo-package-license-tests" {
        nativeBuildInputs = [python];
        ALBEDO_LICENSE_PACKAGES = builtins.toJSON {
          # keep-sorted start
          client = "${runtime.client}";
          client-patched = "${suitePackages.albedo-patched.client}";
          defaults = "${runtime}";
          fff = "${suitePackages.albedo-fff}";
          patched = "${suitePackages.albedo-patched}";
          render = "${runtime.render}";
          server = "${runtime.server}";
          # keep-sorted end
        };
      } ''
        python3 ${../../test/package_licenses_test.py}
        touch $out
      '';

    checks.package-layout = let
      closure = pkgs.closureInfo {rootPaths = [runtime suitePackages.albedo-patched];};
    in
      assert !(suitePackages ? albedo-web);
      assert !(runtime ? web);
      assert !(suitePackages.albedo-patched ? web);
      assert !(runtime ? photon);
      assert !(suitePackages.albedo-patched ? photon);
        runCommand "albedo-package-layout" {} ''
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_formatter.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_linter.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_plugins/linter.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_lsp.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_plugins/lsp.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_rtk.py
          test -f ${runtime}/lib/albedo/albedo/priv/python/albedo_fff.mjs
          test -x ${suitePackages.albedo-fff}/bin/albedo-fff
          # The python check tests this tree before the package exists.
          # The shipment leaves out the Nix recipe beside the kernel Python.
          diff -r -x __pycache__ -x package.nix ${pythonSources} ${runtime}/lib/albedo/albedo/priv/python
          # The E2E checks run the runtime's files: the runtime adds only suite
          # notices, and its launchers name the noticed components.
          launchers=(albedo albedo-acp albedo-server albedo-tui albedo-web)
          : >"$TMPDIR/launchers.diff"
          for name in "''${launchers[@]}"; do
            sed -e 's|${runtime.client}|${e2ePackage.client}|g' -e 's|${runtime.server}|${e2ePackage.server}|g' ${runtime}/bin/$name | cmp - ${e2ePackage}/bin/$name
            echo "Files ${runtime}/bin/$name and ${e2ePackage}/bin/$name differ" >>"$TMPDIR/launchers.diff"
          done
          diff -rq ${runtime} ${e2ePackage} >"$TMPDIR/e2e-package.diff" || (($? == 1))
          if grep -Fvxf "$TMPDIR/launchers.diff" "$TMPDIR/e2e-package.diff" | grep -v -e "^Only in ${runtime}/share/doc/albedo-suite: " -e "^Only in ${runtime}: share$"; then
            echo "The E2E package must match the runtime outside suite notices" >&2
            exit 1
          fi
          if grep -E '/[^/]*-albedo-web(-|$)' ${closure}/store-paths; then
            echo "Suite runtime closure must not include the web UI" >&2
            exit 1
          fi
          if grep -E '/[^/]*-albedo-photon(-|$)' ${closure}/store-paths; then
            echo "Suite runtime closure must not include the iMessage bridge" >&2
            exit 1
          fi
          touch $out
        '';

    checks.python = pythonTests "albedo-python-tests" manifest.python;

    # A check of its own, so the property files never compete with the
    # deadline-sensitive LSP and FFF tests in the python check. Each runs at
    # its own default example count and prints the seeds hypothesis reports.
    checks.python-properties = pythonTests "albedo-python-property-tests" manifest.properties;
  };
}
