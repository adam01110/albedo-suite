{
  # keep-sorted start
  inputs,
  self,
  # keep-sorted end
  ...
}: {
  perSystem = {pkgs, ...}: let
    inherit (pkgs.lib) fileset;
    inherit (pkgs) runCommand;

    homeManagerFailures = import ../../test/home-manager.nix {inherit inputs pkgs suitePackages;};

    suitePackages = self.packages.${pkgs.stdenv.hostPlatform.system};
    runtime = suitePackages.albedo-defaults;
    e2ePackage = runtime.withoutSuiteNotices;
    e2eScript = ../../scripts/test-e2e.py;

    # The runner's own case list, so the source below holds exactly what
    # prepare_source copies and a renamed case fails evaluation.
    e2eCases = let
      parts = builtins.split "\nSUITE_CASES = \\(\n([^)]*)\n\\)\n" (builtins.readFile e2eScript);
    in
      assert pkgs.lib.assertMsg (builtins.length parts == 3) "scripts/test-e2e.py SUITE_CASES block not found";
        pkgs.lib.concatLists (builtins.filter builtins.isList (builtins.split "\"([^\"]+)\"" (builtins.head (builtins.elemAt parts 1))));
    e2eSuite = fileset.toSource {
      root = ../..;
      fileset = fileset.unions ([
          ../../scripts/albedo-monitor.py
          ../../test/fixtures
          ../../test/session_stream_support.py
        ]
        ++ map (case: ../../test + "/${case}") e2eCases);
    };
    # The E2E checks build at once, so each runs two private daemons at a time.
    e2eRunner = "UV_TEST_WHEELS=${runtime.uvTestWheels} python3 ${e2eScript} --source ${runtime.source} --suite ${e2eSuite} --package ${e2ePackage} --jobs 2";

    # Pinned upstream python with the suite overlay, as the server build
    # copies it to priv/python, without waiting for the package builds.
    # The property files need hypothesis, on the kernel runtime's Python.
    propertyPython = pkgs.python315.withPackages (python: [python.hypothesis]);
    # The property files find the scripts and sources beside them.
    propertySuite = fileset.toSource {
      root = ../..;
      fileset = fileset.unions [
        ../../scripts
        ../../src/server/python
        ../../test
      ];
    };

    pythonSources = "${runtime.source}/python";
  in {
    checks.upstream-update =
      runCommand "albedo-upstream-update-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.git
          pkgs.python315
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

    # Upstream's Python complexity limit, over the suite's overlaid modules too.
    checks.python-complexity = runtime.pythonComplexity;

    checks.overlay-tree =
      runCommand "albedo-overlay-tree-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.bash
          pkgs.python315
          # keep-sorted end
        ];
      } ''
        export PYTHONDONTWRITEBYTECODE=1
        export ALBEDO_OVERLAY_TREE=${../../scripts/overlay-tree.sh}
        python3 -m unittest discover -s ${../../test} -p overlay_tree_test.py -v
        touch $out
      '';

    checks.helpers = runCommand "albedo-helper-tests" {nativeBuildInputs = [pkgs.python315];} ''
      export PYTHONDONTWRITEBYTECODE=1
      export ALBEDO_SETTINGS_GUARD=${suitePackages.albedo-settings-guard}/bin/albedo-settings-guard
      export ALBEDO_MCP_LAUNCHER=${suitePackages.albedo-mcp-launcher}/bin/albedo-mcp-launcher
      python3 -m unittest discover -s ${../../test} -p helpers_test.py -v
      touch $out
    '';

    checks.overlay-guard = runCommand "albedo-overlay-guard-tests" {nativeBuildInputs = [pkgs.python315];} ''
      export PYTHONDONTWRITEBYTECODE=1
      export ALBEDO_OVERLAY_TREE=${../../scripts/overlay-tree.sh}
      python3 -m unittest discover -s ${../../test} -p overlay_tree_guard_test.py -v
      touch $out
    '';

    checks.home-manager =
      if homeManagerFailures != []
      then throw "Home Manager cases failed: ${builtins.toJSON homeManagerFailures}"
      else
        runCommand "albedo-home-manager-tests" {} ''
          touch $out
        '';

    checks.opencode-go = runCommand "albedo-opencode-go-tests" {nativeBuildInputs = [runtime.testPython];} ''
      export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
      ${e2eRunner} --case opencode_go_e2e_test.py
      touch $out
    '';

    checks.zed = runCommand "albedo-zed-tests" {nativeBuildInputs = [runtime.testPython];} ''
      export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
      ${e2eRunner} --case zed_e2e_test.py
      touch $out
    '';

    checks.kernel-workspace = runCommand "albedo-kernel-workspace-tests" {nativeBuildInputs = [runtime.testPython];} ''
      export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
      ${e2eRunner} --case kernel_workspace_e2e_test.py
      touch $out
    '';

    checks.tool-images = runCommand "albedo-tool-image-tests" {nativeBuildInputs = [runtime.testPython];} ''
      export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
      ${e2eRunner} --case tool_images_e2e_test.py
      touch $out
    '';

    checks.session-cost-e2e = runCommand "albedo-session-cost-e2e-tests" {nativeBuildInputs = [runtime.testPython];} ''
      export ERL_AFLAGS="-public_key cacerts_path '\"${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt\"'"
      ${e2eRunner} --case session_cost_e2e_test.py
      touch $out
    '';

    checks.session-cost = runCommand "albedo-session-cost-tests" {nativeBuildInputs = [pkgs.beam29Packages.erlang];} ''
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
        nativeBuildInputs = [pkgs.python315];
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

    checks.package-layout = assert !(suitePackages ? albedo-web);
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
        if grep -E '/[^/]*-albedo-web(-|$)' ${pkgs.closureInfo {rootPaths = [runtime suitePackages.albedo-patched];}}/store-paths; then
          echo "Suite runtime closure must not include the web UI" >&2
          exit 1
        fi
        if grep -E '/[^/]*-albedo-photon(-|$)' ${pkgs.closureInfo {rootPaths = [runtime suitePackages.albedo-patched];}}/store-paths; then
          echo "Suite runtime closure must not include the iMessage bridge" >&2
          exit 1
        fi
        touch $out
      '';

    checks.python =
      runCommand "albedo-python-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.beam29Packages.erlang
          pkgs.nodejs
          pkgs.python315
          pkgs.treefmt
          # keep-sorted end
        ];
      } ''
        export PYTHONDONTWRITEBYTECODE=1
        export PYTHONPATH=${pythonSources}
        export ALBEDO_E2E_RUNNER=${../../scripts/test-e2e.py}
        export ALBEDO_UPSTREAM_SOURCE=${runtime.upstream}
        export ALBEDO_FORMATTER_SOURCE=$PYTHONPATH
        export ALBEDO_LINTER_SOURCE=$PYTHONPATH
        export ALBEDO_LSP_SOURCE=$PYTHONPATH
        export ALBEDO_REMOTE_SOURCE=$PYTHONPATH
        export ALBEDO_RTK_SOURCE=$PYTHONPATH
        export ALBEDO_FFF_SOURCE=$PYTHONPATH
        export ALBEDO_FFF_COMMAND=${suitePackages.albedo-fff}/bin/albedo-fff
        export ALBEDO_FFF_ERLANG=${../../src/server/extensions/files/src/albedo_fff.erl}
        export ALBEDO_FFF_SCRIPT=$PYTHONPATH/albedo_fff.mjs
        export PATH=${pkgs.rtk}/bin:${pkgs.ripgrep}/bin:${pkgs.python315Packages.pytest}/bin:$PATH
        export ALBEDO_PYTHON_SOURCE=$PYTHONPATH
        # Each file keeps its own temporary state, so they run at once; their
        # logs print in list order.
        tests=(
          "-m unittest discover -s ${../../test} -p formatter_python_test.py -v"
          "-m unittest discover -s ${../../test} -p files_check_test.py -v"
          "${../../test}/linter_python_test.py -v"
          "${../../test}/e2e_runner_test.py -v"
          "${../../test}/prompt_context_python_test.py -v"
          "-m unittest discover -s ${../../test} -p lazy_mcp_python_test.py -v"
          "${../../test}/lsp_test.py -v"
          "${../../test}/remote_path_test.py -v"
          "${../../test}/remote_staging_test.py -v"
          "-m unittest discover -s ${../../test} -p rtk_python_test.py -v"
          "-m unittest discover -s ${../../test} -p rtk_e2e_test.py -v"
          "${../../test}/fff_test.py -v"
          "${../../test}/fff_stdio_test.py -v"
        )
        for i in "''${!tests[@]}"; do
          # shellcheck disable=SC2086
          python3 ''${tests[$i]} >"$TMPDIR/test-$i.log" 2>&1 &
          pids+=("$!")
        done
        failed=0
        for i in "''${!tests[@]}"; do
          status=0
          wait "''${pids[$i]}" || status=$?
          echo "python3 ''${tests[$i]} exited with $status"
          cat "$TMPDIR/test-$i.log"
          ((status == 0)) || failed=1
        done
        ((failed == 0))
        touch $out
      '';

    # A check of its own, so the property files never compete with the
    # deadline-sensitive LSP and FFF tests in the python check.
    checks.python-properties =
      runCommand "albedo-python-property-tests" {
        nativeBuildInputs = [
          # keep-sorted start
          pkgs.beam29Packages.erlang
          pkgs.git
          pkgs.nodejs
          pkgs.treefmt
          propertyPython
          # keep-sorted end
        ];
      } ''
        export PYTHONDONTWRITEBYTECODE=1
        export PYTHONPATH=${pythonSources}
        export ALBEDO_E2E_RUNNER=${../../scripts/test-e2e.py}
        export ALBEDO_FORMATTER_SOURCE=$PYTHONPATH
        export ALBEDO_LSP_SOURCE=$PYTHONPATH
        export ALBEDO_FFF_SOURCE=$PYTHONPATH
        export ALBEDO_FFF_COMMAND=${suitePackages.albedo-fff}/bin/albedo-fff
        export ALBEDO_FFF_ERLANG=${../../src/server/extensions/files/src/albedo_fff.erl}
        export ALBEDO_FFF_SCRIPT=$PYTHONPATH/albedo_fff.mjs
        export ALBEDO_MONITOR_SOURCE=${../../scripts/albedo-monitor.py}
        export ALBEDO_OVERLAY_TREE=${../../scripts/overlay-tree.sh}
        export ALBEDO_PYTHON_SOURCE=$PYTHONPATH
        export ALBEDO_PY_SOURCE=${propertySuite}/src/server/python
        export ALBEDO_UPDATER=${../../scripts/update-upstream.py}
        export ALBEDO_UPSTREAM_SOURCE=${runtime.upstream}
        export PROPTEST_FIND_READ_LINES=1
        export PATH=${pkgs.rtk}/bin:${pkgs.ripgrep}/bin:$PATH
        # Each file runs at its own default example count, all at once; the
        # logs print in list order with the seeds hypothesis reports.
        tests=(
          "python3 -m unittest discover -s ${propertySuite}/test -p api_docs_property_test.py"
          "python3 -m unittest discover -s ${propertySuite}/test -p escaping_sweep_test.py"
          "python3 ${propertySuite}/test/fff_property_test.py"
          "python3 ${propertySuite}/test/fff_query_property_test.py"
          "python3 ${propertySuite}/test/fff_scope_property_test.py"
          "python3 ${propertySuite}/test/files_check_property_test.py"
          "python3 ${propertySuite}/test/files_line_number_prop_test.py"
          "python3 ${propertySuite}/test/lsp_position_proptest.py"
          "python3 ${propertySuite}/test/monitor_property_test.py"
          "python3 ${propertySuite}/test/proptest/py_lsp_formatter_rtk.py"
          "python3 ${propertySuite}/test/proptest_scripts_test.py"
          "python3 ${propertySuite}/test/proptest_tooling_test.py"
          "${propertyPython}/bin/python3 ${propertySuite}/test/glob_translation_property_test.py"
        )
        for i in "''${!tests[@]}"; do
          # shellcheck disable=SC2086
          ''${tests[$i]} >"$TMPDIR/test-$i.log" 2>&1 &
          pids+=("$!")
        done
        failed=0
        for i in "''${!tests[@]}"; do
          status=0
          wait "''${pids[$i]}" || status=$?
          echo "''${tests[$i]} exited with $status"
          cat "$TMPDIR/test-$i.log"
          ((status == 0)) || failed=1
        done
        ((failed == 0))
        touch $out
      '';
  };
}
