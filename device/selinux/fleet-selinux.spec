# The packages of the fleet's SELinux policy modules for the device's
# policy, automotive. The image builder installs them from the repository
# that containers/fleet-rpms makes of them (ADR 38): each module is
# installed into the policy when its package is, during the image's build,
# since a device whose policy has secure_mode_policyload on takes no module
# once it runs.
#
# fleet-selinux: fleet.cil, the types of what the host shares with the app
# agent and the app agent's domain on an image without QM (ADR 39).
# fleet-selinux-qm: fleet-qm.cil, what QM's domain may reach of them, for an
# image with QM; qm_t comes with the package qm.

%global selinuxtype automotive
%global moduledir %{_datadir}/selinux/packages/%{selinuxtype}

Name:           fleet-selinux
Version:        2
Release:        1
Summary:        SELinux policy module of the fleet's device programs
License:        Apache-2.0
BuildArch:      noarch
Source0:        fleet.cil
Source1:        fleet-qm.cil

Requires(post):   selinux-policy-%{selinuxtype}
Requires(post):   container-selinux
Requires(post):   policycoreutils
Requires(postun): policycoreutils

%description
Gives the host agent's socket in /run/hostlink, the device's seed in
/var/lib/fleet/seed and the app agent's state in /var/lib/app-agent types of
their own, and runs the app agent of an image without QM in a container
domain of its own, fleet_app_agent_t.

%package qm
Summary:          SELinux policy module of the fleet's device programs, for QM
Requires:         %{name} = %{version}-%{release}
Requires(post):   %{name} = %{version}-%{release}
Requires(post):   qm
Requires(post):   policycoreutils
Requires(postun): policycoreutils

%description qm
Lets QM's domain reach the host agent's socket in /run/hostlink and read the
device's seed in /var/lib/fleet/seed, which QM's own policy keeps from it.

%install
install -D -m 0644 %{SOURCE0} %{buildroot}%{moduledir}/fleet.cil
install -D -m 0644 %{SOURCE1} %{buildroot}%{moduledir}/fleet-qm.cil

# -n: the policy is built, not loaded; nothing loads a policy while the
# image is built.
%post
%{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -i %{moduledir}/fleet.cil

%postun
if [ "$1" -eq 0 ]; then
    %{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -r fleet || :
fi

%post qm
%{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -i %{moduledir}/fleet-qm.cil

%postun qm
if [ "$1" -eq 0 ]; then
    %{_sbindir}/semodule -n -s %{selinuxtype} -X 200 -r fleet-qm || :
fi

%files
%{moduledir}/fleet.cil

%files qm
%{moduledir}/fleet-qm.cil
