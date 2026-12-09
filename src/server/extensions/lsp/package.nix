{
  perSystem = {mkGleamPackage, ...}: {
    gleamProjects."extensions/lsp" = mkGleamPackage {dir = ./.;};
  };
}
