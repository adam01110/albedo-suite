{
  perSystem = {pkgs, ...}: let
    inherit (pkgs) writeShellApplication;
  in {
    packages.albedo-settings-guard = writeShellApplication {
      name = "albedo-settings-guard";
      runtimeInputs = [pkgs.sqlite];
      text = builtins.readFile ../../scripts/settings-guard.sh;
    };
  };
}
