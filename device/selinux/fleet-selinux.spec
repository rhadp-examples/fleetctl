# The package of the fleet's SELinux policy module, fleet.cil, for the
# device's policy, automotive. The image builder installs it from the
# repository that containers/fleet-rpms makes of it (ADR 38): the module is
# installed into the policy when the package is, during the image's build,
# since a device whose policy has secure_mode_policyload on takes no module
# once it runs.

%global selinuxtype automotive
%global moduledir %{_datadir}/selinux/packages/%{selinuxtype}

Name:           fleet-selinux
Version:        1
Release:        1
Summary:        SELinux policy module of the fleet's device programs
License:        Apache-2.0
BuildArch:      noarch
Source0:        fleet.cil

Requires(post):   selinux-policy-%{selinuxtype}
Requires(post):   policycoreutils
Requires(postun): policycoreutils

%description
Lets QM's domain reach the host agent's socket in /run/hostlink and read the
device's seed in /var/lib/fleet/seed, which QM's own policy keeps from it.

%install
install -D -m 0644 %{SOURCE0} %{buildroot}%{moduledir}/fleet.cil

%post
# -n: the policy is built, not loaded; nothing loads a policy while the
# image is built.
%{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -i %{moduledir}/fleet.cil

%postun
if [ "$1" -eq 0 ]; then
    %{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -r fleet || :
fi

%files
%{moduledir}/fleet.cil
