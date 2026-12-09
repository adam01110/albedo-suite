{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/linter" = mkGleamPackage {dir = ./.;};
  };
}
