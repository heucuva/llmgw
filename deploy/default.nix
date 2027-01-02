{ pkgs ? import <nixpkgs> {}, binary, sha256 }:
let
  verified = builtins.path {
    path = builtins.toPath binary;
    name = "llmgw";
    recursive = false;
    inherit sha256;
  };
in pkgs.runCommand "llmgw" {} ''
  install -Dm555 ${verified} "$out/bin/llmgw"
  "$out/bin/llmgw" --version
''
