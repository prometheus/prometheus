// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package aws

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2Types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/refresh"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

// Struct for test data.
type ecsDataStore struct {
	region string

	clusters           []ecsTypes.Cluster
	services           []ecsTypes.Service
	tasks              []ecsTypes.Task
	containerInstances []ecsTypes.ContainerInstance
	ec2Instances       map[string]ec2InstanceInfo // EC2 instance ID to instance info
	eniPublicIPs       map[string]string          // ENI ID to public IP
}

func TestECSDiscoveryListClusterARNs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// iterate through the test cases
	for _, tt := range []struct {
		name     string
		ecsData  *ecsDataStore
		expected []string
	}{
		{
			name: "MultipleClusters",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("test-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
					{
						ClusterName: strptr("prod-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/prod-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
			},
			expected: []string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
				"arn:aws:ecs:us-west-2:123456789012:cluster/prod-cluster",
			},
		},
		{
			name: "SingleCluster",
			ecsData: &ecsDataStore{
				region: "us-east-1",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("single-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/single-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
			},
			expected: []string{
				"arn:aws:ecs:us-east-1:123456789012:cluster/single-cluster",
			},
		},
		{
			name: "NoClusters",
			ecsData: &ecsDataStore{
				region:   "us-east-1",
				clusters: []ecsTypes.Cluster{},
			},
			expected: nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 10,
				},
			}

			clusters, err := d.listClusterARNs(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.expected, clusters)
		})
	}
}

func TestECSDiscoveryDescribeClusters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// iterate through the test cases
	for _, tt := range []struct {
		name        string
		ecsData     *ecsDataStore
		clusterARNs []string
		expected    map[string]ecsTypes.Cluster
	}{
		{
			name: "SingleClusterWithTags",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("test-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Environment"), Value: strptr("test")},
							{Key: strptr("Team"), Value: strptr("backend")},
						},
					},
				},
			},
			clusterARNs: []string{"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"},
			expected: map[string]ecsTypes.Cluster{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster": {
					ClusterName: strptr("test-cluster"),
					ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					Status:      strptr("ACTIVE"),
					Tags: []ecsTypes.Tag{
						{Key: strptr("Environment"), Value: strptr("test")},
						{Key: strptr("Team"), Value: strptr("backend")},
					},
				},
			},
		},
		{
			name: "MultipleClusters",
			ecsData: &ecsDataStore{
				region: "us-east-1",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("cluster-1"),
						ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/cluster-1"),
						Status:      strptr("ACTIVE"),
					},
					{
						ClusterName: strptr("cluster-2"),
						ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/cluster-2"),
						Status:      strptr("DRAINING"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Stage"), Value: strptr("prod")},
						},
					},
				},
			},
			clusterARNs: []string{
				"arn:aws:ecs:us-east-1:123456789012:cluster/cluster-1",
				"arn:aws:ecs:us-east-1:123456789012:cluster/cluster-2",
			},
			expected: map[string]ecsTypes.Cluster{
				"arn:aws:ecs:us-east-1:123456789012:cluster/cluster-1": {
					ClusterName: strptr("cluster-1"),
					ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/cluster-1"),
					Status:      strptr("ACTIVE"),
				},
				"arn:aws:ecs:us-east-1:123456789012:cluster/cluster-2": {
					ClusterName: strptr("cluster-2"),
					ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/cluster-2"),
					Status:      strptr("DRAINING"),
					Tags: []ecsTypes.Tag{
						{Key: strptr("Stage"), Value: strptr("prod")},
					},
				},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 10,
				},
			}

			clusterMap, err := d.describeClusters(ctx, tt.clusterARNs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, clusterMap)
		})
	}
}

func TestECSDiscoveryListServiceARNs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tt := range []struct {
		name        string
		ecsData     *ecsDataStore
		clusterARNs []string
		expected    map[string][]string
	}{
		{
			name: "SingleClusterWithServices",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("web-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
					{
						ServiceName: strptr("api-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
			},
			clusterARNs: []string{"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"},
			expected: map[string][]string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster": {
					"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service",
					"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service",
				},
			},
		},
		{
			name: "MultipleClusters",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("web-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/cluster-1/web-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/cluster-1"),
						Status:      strptr("ACTIVE"),
					},
					{
						ServiceName: strptr("api-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/cluster-2/api-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/cluster-2"),
						Status:      strptr("ACTIVE"),
					},
				},
			},
			clusterARNs: []string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/cluster-1",
				"arn:aws:ecs:us-west-2:123456789012:cluster/cluster-2",
			},
			expected: map[string][]string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/cluster-1": {
					"arn:aws:ecs:us-west-2:123456789012:service/cluster-1/web-service",
				},
				"arn:aws:ecs:us-west-2:123456789012:cluster/cluster-2": {
					"arn:aws:ecs:us-west-2:123456789012:service/cluster-2/api-service",
				},
			},
		},
		{
			name: "EmptyCluster",
			ecsData: &ecsDataStore{
				region:   "us-west-2",
				services: []ecsTypes.Service{},
			},
			clusterARNs: []string{"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"},
			expected: map[string][]string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster": nil,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 2,
				},
			}

			serviceMap, err := d.listServiceARNs(ctx, tt.clusterARNs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, serviceMap)
		})
	}
}

func TestECSDiscoveryDescribeServices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tt := range []struct {
		name        string
		ecsData     *ecsDataStore
		clusterARN  string
		serviceARNs []string
		expected    map[string]ecsTypes.Service
	}{
		{
			name: "ServicesWithTags",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("web-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Environment"), Value: strptr("production")},
							{Key: strptr("Team"), Value: strptr("platform")},
						},
					},
					{
						ServiceName: strptr("api-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Environment"), Value: strptr("staging")},
						},
					},
				},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			serviceARNs: []string{
				"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service",
				"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service",
			},
			expected: map[string]ecsTypes.Service{
				"web-service": {
					ServiceName: strptr("web-service"),
					ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
					ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					Status:      strptr("ACTIVE"),
					Tags: []ecsTypes.Tag{
						{Key: strptr("Environment"), Value: strptr("production")},
						{Key: strptr("Team"), Value: strptr("platform")},
					},
				},
				"api-service": {
					ServiceName: strptr("api-service"),
					ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service"),
					ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					Status:      strptr("ACTIVE"),
					Tags: []ecsTypes.Tag{
						{Key: strptr("Environment"), Value: strptr("staging")},
					},
				},
			},
		},
		{
			name: "SkipServiceWithoutName",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				services: []ecsTypes.Service{
					{
						ServiceArn: strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
						ClusterArn: strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					},
					{
						ServiceName: strptr("api-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					},
				},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			serviceARNs: []string{
				"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service",
				"arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service",
			},
			expected: map[string]ecsTypes.Service{
				"api-service": {
					ServiceName: strptr("api-service"),
					ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/api-service"),
					ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
				},
			},
		},
		{
			name: "EmptyServiceList",
			ecsData: &ecsDataStore{
				region:   "us-west-2",
				services: []ecsTypes.Service{},
			},
			clusterARN:  "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			serviceARNs: []string{},
			expected:    map[string]ecsTypes.Service{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 2,
				},
			}

			services, err := d.describeServices(ctx, tt.clusterARN, tt.serviceARNs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, services)
		})
	}
}

func TestECSDiscoveryDescribeContainerInstances(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tt := range []struct {
		name       string
		ecsData    *ecsDataStore
		clusterARN string
		tasks      []ecsTypes.Task
		expected   map[string]string
	}{
		{
			name: "EC2Tasks",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				containerInstances: []ecsTypes.ContainerInstance{
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
						Ec2InstanceId:        strptr("i-1234567890abcdef0"),
					},
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/xyz789"),
						Ec2InstanceId:        strptr("i-0987654321fedcba0"),
					},
				},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			tasks: []ecsTypes.Task{
				{
					TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
					LaunchType:           ecsTypes.LaunchTypeEc2,
				},
				{
					TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2"),
					ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/xyz789"),
					LaunchType:           ecsTypes.LaunchTypeEc2,
				},
			},
			expected: map[string]string{
				"arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123": "i-1234567890abcdef0",
				"arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/xyz789": "i-0987654321fedcba0",
			},
		},
		{
			name: "FargateTasks",
			ecsData: &ecsDataStore{
				region:             "us-west-2",
				containerInstances: []ecsTypes.ContainerInstance{},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			tasks: []ecsTypes.Task{
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					LaunchType: ecsTypes.LaunchTypeFargate,
				},
			},
			expected: map[string]string{},
		},
		{
			name: "MixedTasks",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				containerInstances: []ecsTypes.ContainerInstance{
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
						Ec2InstanceId:        strptr("i-1234567890abcdef0"),
					},
				},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			tasks: []ecsTypes.Task{
				{
					TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-ec2"),
					ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
					LaunchType:           ecsTypes.LaunchTypeEc2,
				},
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-fargate"),
					LaunchType: ecsTypes.LaunchTypeFargate,
				},
			},
			expected: map[string]string{
				"arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123": "i-1234567890abcdef0",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 2,
				},
			}

			containerInstances, err := d.describeContainerInstances(ctx, tt.clusterARN, tt.tasks)
			require.NoError(t, err)
			require.Equal(t, tt.expected, containerInstances)
		})
	}
}

func TestECSDiscoveryDescribeEC2Instances(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tt := range []struct {
		name        string
		ecsData     *ecsDataStore
		instanceIDs []string
		expected    map[string]ec2InstanceInfo
	}{
		{
			name: "InstancesWithTags",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				ec2Instances: map[string]ec2InstanceInfo{
					"i-1234567890abcdef0": {
						privateIP:    "10.0.1.50",
						publicIP:     "54.1.2.3",
						subnetID:     "subnet-12345",
						instanceType: "t3.medium",
						tags: map[string]string{
							"Name":        "ecs-host-1",
							"Environment": "production",
						},
					},
					"i-0987654321fedcba0": {
						privateIP:    "10.0.1.75",
						publicIP:     "54.2.3.4",
						subnetID:     "subnet-67890",
						instanceType: "t3.large",
						tags: map[string]string{
							"Name": "ecs-host-2",
							"Team": "platform",
						},
					},
				},
			},
			instanceIDs: []string{"i-1234567890abcdef0", "i-0987654321fedcba0"},
			expected: map[string]ec2InstanceInfo{
				"i-1234567890abcdef0": {
					privateIP:    "10.0.1.50",
					publicIP:     "54.1.2.3",
					subnetID:     "subnet-12345",
					instanceType: "t3.medium",
					tags: map[string]string{
						"Name":        "ecs-host-1",
						"Environment": "production",
					},
				},
				"i-0987654321fedcba0": {
					privateIP:    "10.0.1.75",
					publicIP:     "54.2.3.4",
					subnetID:     "subnet-67890",
					instanceType: "t3.large",
					tags: map[string]string{
						"Name": "ecs-host-2",
						"Team": "platform",
					},
				},
			},
		},
		{
			name: "EmptyList",
			ecsData: &ecsDataStore{
				region:       "us-west-2",
				ec2Instances: map[string]ec2InstanceInfo{},
			},
			instanceIDs: []string{},
			expected:    map[string]ec2InstanceInfo{},
		},
		{
			name: "InstanceWithoutPublicIP",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				ec2Instances: map[string]ec2InstanceInfo{
					"i-privateonly": {
						privateIP:    "10.0.1.100",
						publicIP:     "",
						subnetID:     "subnet-private",
						instanceType: "t3.micro",
						tags:         map[string]string{},
					},
				},
			},
			instanceIDs: []string{"i-privateonly"},
			expected: map[string]ec2InstanceInfo{
				"i-privateonly": {
					privateIP:    "10.0.1.100",
					publicIP:     "",
					subnetID:     "subnet-private",
					instanceType: "t3.micro",
					tags:         map[string]string{},
				},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ec2Client := newMockECSEC2Client(tt.ecsData.ec2Instances, nil)

			d := &ECSDiscovery{
				ec2: ec2Client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 2,
				},
			}

			instances, err := d.describeEC2Instances(ctx, tt.instanceIDs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, instances)
		})
	}
}

func TestECSDiscoveryDescribeNetworkInterfaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tt := range []struct {
		name     string
		ecsData  *ecsDataStore
		tasks    []ecsTypes.Task
		expected map[string]string
	}{
		{
			name: "AwsvpcTasksWithPublicIPs",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				eniPublicIPs: map[string]string{
					"eni-12345": "52.1.2.3",
					"eni-67890": "52.2.3.4",
				},
			},
			tasks: []ecsTypes.Task{
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					LaunchType: ecsTypes.LaunchTypeFargate,
					Attachments: []ecsTypes.Attachment{
						{
							Type: strptr("ElasticNetworkInterface"),
							Details: []ecsTypes.KeyValuePair{
								{Name: strptr("networkInterfaceId"), Value: strptr("eni-12345")},
								{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.100")},
							},
						},
					},
				},
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2"),
					LaunchType: ecsTypes.LaunchTypeFargate,
					Attachments: []ecsTypes.Attachment{
						{
							Type: strptr("ElasticNetworkInterface"),
							Details: []ecsTypes.KeyValuePair{
								{Name: strptr("networkInterfaceId"), Value: strptr("eni-67890")},
								{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.200")},
							},
						},
					},
				},
			},
			expected: map[string]string{
				"eni-12345": "52.1.2.3",
				"eni-67890": "52.2.3.4",
			},
		},
		{
			name: "AwsvpcTasksWithoutPublicIPs",
			ecsData: &ecsDataStore{
				region:       "us-west-2",
				eniPublicIPs: map[string]string{},
			},
			tasks: []ecsTypes.Task{
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					LaunchType: ecsTypes.LaunchTypeFargate,
					Attachments: []ecsTypes.Attachment{
						{
							Type: strptr("ElasticNetworkInterface"),
							Details: []ecsTypes.KeyValuePair{
								{Name: strptr("networkInterfaceId"), Value: strptr("eni-private")},
								{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.100")},
							},
						},
					},
				},
			},
			expected: map[string]string{},
		},
		{
			name: "BridgeTasksNoENI",
			ecsData: &ecsDataStore{
				region:       "us-west-2",
				eniPublicIPs: map[string]string{},
			},
			tasks: []ecsTypes.Task{
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					LaunchType: ecsTypes.LaunchTypeEc2,
					// No ENI attachment for bridge networking
					Attachments: []ecsTypes.Attachment{},
				},
			},
			expected: map[string]string{},
		},
		{
			name: "MixedTasks",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				eniPublicIPs: map[string]string{
					"eni-fargate": "52.1.2.3",
				},
			},
			tasks: []ecsTypes.Task{
				{
					TaskArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-fargate"),
					LaunchType: ecsTypes.LaunchTypeFargate,
					Attachments: []ecsTypes.Attachment{
						{
							Type: strptr("ElasticNetworkInterface"),
							Details: []ecsTypes.KeyValuePair{
								{Name: strptr("networkInterfaceId"), Value: strptr("eni-fargate")},
								{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.100")},
							},
						},
					},
				},
				{
					TaskArn:     strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-bridge"),
					LaunchType:  ecsTypes.LaunchTypeEc2,
					Attachments: []ecsTypes.Attachment{},
				},
			},
			expected: map[string]string{
				"eni-fargate": "52.1.2.3",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ec2Client := newMockECSEC2Client(nil, tt.ecsData.eniPublicIPs)

			d := &ECSDiscovery{
				ec2: ec2Client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 2,
				},
			}

			eniMap, err := d.describeNetworkInterfaces(ctx, tt.tasks)
			require.NoError(t, err)
			require.Equal(t, tt.expected, eniMap)
		})
	}
}

func TestECSDiscoveryListTaskARNs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// iterate through the test cases
	for _, tt := range []struct {
		name        string
		ecsData     *ecsDataStore
		clusterARNs []string
		expected    map[string][]string
	}{
		{
			name: "TasksInCluster",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Group:             strptr("service:web-service"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
					},
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Group:             strptr("service:web-service"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
					},
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-3"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Group:             strptr("service:api-service"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/api-task:2"),
					},
				},
			},
			clusterARNs: []string{"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"},
			expected: map[string][]string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster": {
					"arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1",
					"arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2",
					"arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-3",
				},
			},
		},
		{
			name: "EmptyCluster",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				tasks:  []ecsTypes.Task{},
			},
			clusterARNs: []string{"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"},
			expected: map[string][]string{
				"arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster": nil,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 1,
				},
			}

			taskMap, err := d.listTaskARNs(ctx, tt.clusterARNs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, taskMap)
		})
	}
}

func TestECSDiscoveryDescribeTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// iterate through the test cases
	for _, tt := range []struct {
		name       string
		ecsData    *ecsDataStore
		clusterARN string
		taskARNs   []string
		expected   []ecsTypes.Task
	}{
		{
			name: "TasksInCluster",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Group:             strptr("service:web-service"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
						LastStatus:        strptr("RUNNING"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Environment"), Value: strptr("production")},
						},
					},
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Group:             strptr("service:api-service"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/api-task:2"),
						LastStatus:        strptr("RUNNING"),
					},
				},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			taskARNs: []string{
				"arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1",
				"arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2",
			},
			expected: []ecsTypes.Task{
				{
					TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
					ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					Group:             strptr("service:web-service"),
					TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
					LastStatus:        strptr("RUNNING"),
					Tags: []ecsTypes.Tag{
						{Key: strptr("Environment"), Value: strptr("production")},
					},
				},
				{
					TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-2"),
					ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
					Group:             strptr("service:api-service"),
					TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/api-task:2"),
					LastStatus:        strptr("RUNNING"),
				},
			},
		},
		{
			name: "EmptyTaskList",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				tasks:  []ecsTypes.Task{},
			},
			clusterARN: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
			taskARNs:   []string{},
			expected:   nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockECSClient(tt.ecsData)

			d := &ECSDiscovery{
				ecs: client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					RequestConcurrency: 1,
				},
			}

			tasks, err := d.describeTasks(ctx, tt.clusterARN, tt.taskARNs)
			require.NoError(t, err)
			require.Equal(t, tt.expected, tasks)
		})
	}
}

func TestECSDiscoveryRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tests := []struct {
		name     string
		ecsData  *ecsDataStore
		expected []*targetgroup.Group
	}{
		{
			name: "SingleClusterWithTasks",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("test-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("Environment"), Value: strptr("test")},
						},
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("web-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
						Tags: []ecsTypes.Tag{
							{Key: strptr("App"), Value: strptr("web")},
						},
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
						Group:             strptr("service:web-service"),
						LaunchType:        ecsTypes.LaunchTypeFargate,
						LastStatus:        strptr("RUNNING"),
						DesiredStatus:     strptr("RUNNING"),
						HealthStatus:      ecsTypes.HealthStatusHealthy,
						AvailabilityZone:  strptr("us-west-2a"),
						PlatformFamily:    strptr("Linux"),
						PlatformVersion:   strptr("1.4.0"),
						Attachments: []ecsTypes.Attachment{
							{
								Type: strptr("ElasticNetworkInterface"),
								Details: []ecsTypes.KeyValuePair{
									{Name: strptr("subnetId"), Value: strptr("subnet-12345")},
									{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.100")},
									{Name: strptr("networkInterfaceId"), Value: strptr("eni-fargate-123")},
								},
							},
						},
						Tags: []ecsTypes.Tag{
							{Key: strptr("Version"), Value: strptr("v1.0")},
						},
					},
				},
				eniPublicIPs: map[string]string{
					"eni-fargate-123": "52.1.2.3",
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:                   model.LabelValue("10.0.1.100:80"),
							"__meta_ecs_cluster":                 model.LabelValue("test-cluster"),
							"__meta_ecs_cluster_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
							"__meta_ecs_service":                 model.LabelValue("web-service"),
							"__meta_ecs_service_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web-service"),
							"__meta_ecs_service_status":          model.LabelValue("ACTIVE"),
							"__meta_ecs_task_group":              model.LabelValue("service:web-service"),
							"__meta_ecs_task_arn":                model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
							"__meta_ecs_task_definition":         model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/web-task:1"),
							"__meta_ecs_region":                  model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone":       model.LabelValue("us-west-2a"),
							"__meta_ecs_subnet_id":               model.LabelValue("subnet-12345"),
							"__meta_ecs_ip_address":              model.LabelValue("10.0.1.100"),
							"__meta_ecs_launch_type":             model.LabelValue("FARGATE"),
							"__meta_ecs_desired_status":          model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":             model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":           model.LabelValue("HEALTHY"),
							"__meta_ecs_platform_family":         model.LabelValue("Linux"),
							"__meta_ecs_platform_version":        model.LabelValue("1.4.0"),
							"__meta_ecs_network_mode":            model.LabelValue("awsvpc"),
							"__meta_ecs_public_ip":               model.LabelValue("52.1.2.3"),
							"__meta_ecs_tag_cluster_Environment": model.LabelValue("test"),
							"__meta_ecs_tag_service_App":         model.LabelValue("web"),
							"__meta_ecs_tag_task_Version":        model.LabelValue("v1.0"),
						},
					},
				},
			},
		},
		{
			name: "NoTasks",
			ecsData: &ecsDataStore{
				region: "us-east-1",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("empty-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/empty-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("empty-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-east-1:123456789012:service/empty-cluster/empty-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-east-1:123456789012:cluster/empty-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-east-1:123456789012:cluster/empty-cluster",
				},
			},
		},
		{
			name: "TaskWithoutENI",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("test-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("service-1"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/service-1"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/task-def:1"),
						Group:             strptr("service:service-1"),
						LaunchType:        ecsTypes.LaunchTypeEc2,
						LastStatus:        strptr("RUNNING"),
						DesiredStatus:     strptr("RUNNING"),
						HealthStatus:      ecsTypes.HealthStatusHealthy,
						AvailabilityZone:  strptr("us-west-2a"),
						// No attachments - should be skipped
						Attachments: []ecsTypes.Attachment{},
					},
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
				},
			},
		},
		{
			name: "StandaloneTaskWithCustomGroup",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("standalone-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/standalone-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{},
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/standalone-cluster/task-standalone"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/standalone-cluster"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/standalone-task:1"),
						Group:             strptr("batch-jobs"),
						LaunchType:        ecsTypes.LaunchTypeFargate,
						LastStatus:        strptr("RUNNING"),
						DesiredStatus:     strptr("RUNNING"),
						HealthStatus:      ecsTypes.HealthStatusHealthy,
						AvailabilityZone:  strptr("us-west-2a"),
						Attachments: []ecsTypes.Attachment{
							{
								Type: strptr("ElasticNetworkInterface"),
								Details: []ecsTypes.KeyValuePair{
									{Name: strptr("subnetId"), Value: strptr("subnet-standalone-1")},
									{Name: strptr("privateIPv4Address"), Value: strptr("10.0.4.10")},
									{Name: strptr("networkInterfaceId"), Value: strptr("eni-standalone-123")},
								},
							},
						},
						Tags: []ecsTypes.Tag{
							{Key: strptr("Role"), Value: strptr("batch")},
						},
					},
				},
				eniPublicIPs: map[string]string{
					"eni-standalone-123": "52.4.5.6",
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/standalone-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:             model.LabelValue("10.0.4.10:80"),
							"__meta_ecs_cluster":           model.LabelValue("standalone-cluster"),
							"__meta_ecs_cluster_arn":       model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/standalone-cluster"),
							"__meta_ecs_task_group":        model.LabelValue("batch-jobs"),
							"__meta_ecs_task_arn":          model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/standalone-cluster/task-standalone"),
							"__meta_ecs_task_definition":   model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/standalone-task:1"),
							"__meta_ecs_region":            model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone": model.LabelValue("us-west-2a"),
							"__meta_ecs_subnet_id":         model.LabelValue("subnet-standalone-1"),
							"__meta_ecs_ip_address":        model.LabelValue("10.0.4.10"),
							"__meta_ecs_launch_type":       model.LabelValue("FARGATE"),
							"__meta_ecs_desired_status":    model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":       model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":     model.LabelValue("HEALTHY"),
							"__meta_ecs_network_mode":      model.LabelValue("awsvpc"),
							"__meta_ecs_public_ip":         model.LabelValue("52.4.5.6"),
							"__meta_ecs_tag_task_Role":     model.LabelValue("batch"),
						},
					},
				},
			},
		},
		{
			name: "TaskWithBridgeNetworking",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("test-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("bridge-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/bridge-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-bridge"),
						ClusterArn:           strptr("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
						TaskDefinitionArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/bridge-task:1"),
						Group:                strptr("service:bridge-service"),
						LaunchType:           ecsTypes.LaunchTypeEc2,
						LastStatus:           strptr("RUNNING"),
						DesiredStatus:        strptr("RUNNING"),
						HealthStatus:         ecsTypes.HealthStatusHealthy,
						AvailabilityZone:     strptr("us-west-2a"),
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
						Attachments:          []ecsTypes.Attachment{},
					},
				},
				containerInstances: []ecsTypes.ContainerInstance{
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
						Ec2InstanceId:        strptr("i-1234567890abcdef0"),
						Status:               strptr("ACTIVE"),
					},
				},
				ec2Instances: map[string]ec2InstanceInfo{
					"i-1234567890abcdef0": {
						privateIP:    "10.0.1.50",
						publicIP:     "54.1.2.3",
						subnetID:     "subnet-bridge-1",
						instanceType: "t3.medium",
						tags: map[string]string{
							"Name":        "ecs-host-1",
							"Environment": "production",
						},
					},
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:                   model.LabelValue("10.0.1.50:80"),
							"__meta_ecs_cluster":                 model.LabelValue("test-cluster"),
							"__meta_ecs_cluster_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"),
							"__meta_ecs_service":                 model.LabelValue("bridge-service"),
							"__meta_ecs_service_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/bridge-service"),
							"__meta_ecs_service_status":          model.LabelValue("ACTIVE"),
							"__meta_ecs_task_group":              model.LabelValue("service:bridge-service"),
							"__meta_ecs_task_arn":                model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-bridge"),
							"__meta_ecs_task_definition":         model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/bridge-task:1"),
							"__meta_ecs_region":                  model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone":       model.LabelValue("us-west-2a"),
							"__meta_ecs_ip_address":              model.LabelValue("10.0.1.50"),
							"__meta_ecs_subnet_id":               model.LabelValue("subnet-bridge-1"),
							"__meta_ecs_launch_type":             model.LabelValue("EC2"),
							"__meta_ecs_desired_status":          model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":             model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":           model.LabelValue("HEALTHY"),
							"__meta_ecs_network_mode":            model.LabelValue("bridge"),
							"__meta_ecs_container_instance_arn":  model.LabelValue("arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/abc123"),
							"__meta_ecs_ec2_instance_id":         model.LabelValue("i-1234567890abcdef0"),
							"__meta_ecs_ec2_instance_type":       model.LabelValue("t3.medium"),
							"__meta_ecs_ec2_instance_private_ip": model.LabelValue("10.0.1.50"),
							"__meta_ecs_ec2_instance_public_ip":  model.LabelValue("54.1.2.3"),
							"__meta_ecs_public_ip":               model.LabelValue("54.1.2.3"),
							"__meta_ecs_tag_ec2_Name":            model.LabelValue("ecs-host-1"),
							"__meta_ecs_tag_ec2_Environment":     model.LabelValue("production"),
						},
					},
				},
			},
		},
		{
			name: "MixedNetworkingModes",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("mixed-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("mixed-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/mixed-cluster/mixed-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/mixed-cluster/task-awsvpc"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/awsvpc-task:1"),
						Group:             strptr("service:mixed-service"),
						LaunchType:        ecsTypes.LaunchTypeFargate,
						LastStatus:        strptr("RUNNING"),
						DesiredStatus:     strptr("RUNNING"),
						HealthStatus:      ecsTypes.HealthStatusHealthy,
						AvailabilityZone:  strptr("us-west-2a"),
						Attachments: []ecsTypes.Attachment{
							{
								Type: strptr("ElasticNetworkInterface"),
								Details: []ecsTypes.KeyValuePair{
									{Name: strptr("subnetId"), Value: strptr("subnet-12345")},
									{Name: strptr("privateIPv4Address"), Value: strptr("10.0.2.100")},
									{Name: strptr("networkInterfaceId"), Value: strptr("eni-mixed-awsvpc")},
								},
							},
						},
					},
					{
						TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/mixed-cluster/task-bridge"),
						ClusterArn:           strptr("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
						TaskDefinitionArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/bridge-task:1"),
						Group:                strptr("service:mixed-service"),
						LaunchType:           ecsTypes.LaunchTypeEc2,
						LastStatus:           strptr("RUNNING"),
						DesiredStatus:        strptr("RUNNING"),
						HealthStatus:         ecsTypes.HealthStatusHealthy,
						AvailabilityZone:     strptr("us-west-2b"),
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/mixed-cluster/xyz789"),
						Attachments:          []ecsTypes.Attachment{},
					},
				},
				containerInstances: []ecsTypes.ContainerInstance{
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/mixed-cluster/xyz789"),
						Ec2InstanceId:        strptr("i-0987654321fedcba0"),
						Status:               strptr("ACTIVE"),
					},
				},
				ec2Instances: map[string]ec2InstanceInfo{
					"i-0987654321fedcba0": {
						privateIP:    "10.0.1.75",
						publicIP:     "54.2.3.4",
						subnetID:     "subnet-bridge-2",
						instanceType: "t3.large",
						tags: map[string]string{
							"Name": "mixed-host",
							"Team": "platform",
						},
					},
				},
				eniPublicIPs: map[string]string{
					"eni-mixed-awsvpc": "52.2.3.4",
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:             model.LabelValue("10.0.2.100:80"),
							"__meta_ecs_cluster":           model.LabelValue("mixed-cluster"),
							"__meta_ecs_cluster_arn":       model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
							"__meta_ecs_service":           model.LabelValue("mixed-service"),
							"__meta_ecs_service_arn":       model.LabelValue("arn:aws:ecs:us-west-2:123456789012:service/mixed-cluster/mixed-service"),
							"__meta_ecs_service_status":    model.LabelValue("ACTIVE"),
							"__meta_ecs_task_group":        model.LabelValue("service:mixed-service"),
							"__meta_ecs_task_arn":          model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/mixed-cluster/task-awsvpc"),
							"__meta_ecs_task_definition":   model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/awsvpc-task:1"),
							"__meta_ecs_region":            model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone": model.LabelValue("us-west-2a"),
							"__meta_ecs_ip_address":        model.LabelValue("10.0.2.100"),
							"__meta_ecs_subnet_id":         model.LabelValue("subnet-12345"),
							"__meta_ecs_launch_type":       model.LabelValue("FARGATE"),
							"__meta_ecs_desired_status":    model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":       model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":     model.LabelValue("HEALTHY"),
							"__meta_ecs_network_mode":      model.LabelValue("awsvpc"),
							"__meta_ecs_public_ip":         model.LabelValue("52.2.3.4"),
						},
						{
							model.AddressLabel:                   model.LabelValue("10.0.1.75:80"),
							"__meta_ecs_cluster":                 model.LabelValue("mixed-cluster"),
							"__meta_ecs_cluster_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/mixed-cluster"),
							"__meta_ecs_service":                 model.LabelValue("mixed-service"),
							"__meta_ecs_service_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:service/mixed-cluster/mixed-service"),
							"__meta_ecs_service_status":          model.LabelValue("ACTIVE"),
							"__meta_ecs_task_group":              model.LabelValue("service:mixed-service"),
							"__meta_ecs_task_arn":                model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/mixed-cluster/task-bridge"),
							"__meta_ecs_task_definition":         model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/bridge-task:1"),
							"__meta_ecs_region":                  model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone":       model.LabelValue("us-west-2b"),
							"__meta_ecs_ip_address":              model.LabelValue("10.0.1.75"),
							"__meta_ecs_subnet_id":               model.LabelValue("subnet-bridge-2"),
							"__meta_ecs_launch_type":             model.LabelValue("EC2"),
							"__meta_ecs_desired_status":          model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":             model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":           model.LabelValue("HEALTHY"),
							"__meta_ecs_network_mode":            model.LabelValue("bridge"),
							"__meta_ecs_container_instance_arn":  model.LabelValue("arn:aws:ecs:us-west-2:123456789012:container-instance/mixed-cluster/xyz789"),
							"__meta_ecs_ec2_instance_id":         model.LabelValue("i-0987654321fedcba0"),
							"__meta_ecs_ec2_instance_type":       model.LabelValue("t3.large"),
							"__meta_ecs_ec2_instance_private_ip": model.LabelValue("10.0.1.75"),
							"__meta_ecs_ec2_instance_public_ip":  model.LabelValue("54.2.3.4"),
							"__meta_ecs_public_ip":               model.LabelValue("54.2.3.4"),
							"__meta_ecs_tag_ec2_Name":            model.LabelValue("mixed-host"),
							"__meta_ecs_tag_ec2_Team":            model.LabelValue("platform"),
						},
					},
				},
			},
		},
		{
			name: "EC2WithAwsvpcNetworking",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("ec2-awsvpc-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/ec2-awsvpc-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				services: []ecsTypes.Service{
					{
						ServiceName: strptr("ec2-awsvpc-service"),
						ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/ec2-awsvpc-cluster/ec2-awsvpc-service"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/ec2-awsvpc-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/ec2-awsvpc-cluster/task-ec2-awsvpc"),
						ClusterArn:           strptr("arn:aws:ecs:us-west-2:123456789012:cluster/ec2-awsvpc-cluster"),
						TaskDefinitionArn:    strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/ec2-awsvpc-task:1"),
						Group:                strptr("service:ec2-awsvpc-service"),
						LaunchType:           ecsTypes.LaunchTypeEc2,
						LastStatus:           strptr("RUNNING"),
						DesiredStatus:        strptr("RUNNING"),
						HealthStatus:         ecsTypes.HealthStatusHealthy,
						AvailabilityZone:     strptr("us-west-2c"),
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/ec2-awsvpc-cluster/def456"),
						// Has BOTH ENI attachment AND container instance ARN - should use ENI
						Attachments: []ecsTypes.Attachment{
							{
								Type: strptr("ElasticNetworkInterface"),
								Details: []ecsTypes.KeyValuePair{
									{Name: strptr("subnetId"), Value: strptr("subnet-99999")},
									{Name: strptr("privateIPv4Address"), Value: strptr("10.0.3.200")},
									{Name: strptr("networkInterfaceId"), Value: strptr("eni-ec2-awsvpc")},
								},
							},
						},
					},
				},
				eniPublicIPs: map[string]string{
					"eni-ec2-awsvpc": "52.3.4.5",
				},
				// Container instance data - IP should NOT be used, but instance type SHOULD be used
				containerInstances: []ecsTypes.ContainerInstance{
					{
						ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/ec2-awsvpc-cluster/def456"),
						Ec2InstanceId:        strptr("i-ec2awsvpcinstance"),
						Status:               strptr("ACTIVE"),
					},
				},
				ec2Instances: map[string]ec2InstanceInfo{
					"i-ec2awsvpcinstance": {
						privateIP:    "10.0.9.99",    // This IP should NOT be used (ENI IP is used instead)
						publicIP:     "54.3.4.5",     // This public IP SHOULD be exposed
						subnetID:     "subnet-wrong", // This subnet should NOT be used (ENI subnet is used instead)
						instanceType: "c5.2xlarge",   // This instance type SHOULD be used
						tags: map[string]string{
							"Name":  "ec2-awsvpc-host",
							"Owner": "team-a",
						},
					},
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/ec2-awsvpc-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:                   model.LabelValue("10.0.3.200:80"),
							"__meta_ecs_cluster":                 model.LabelValue("ec2-awsvpc-cluster"),
							"__meta_ecs_cluster_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/ec2-awsvpc-cluster"),
							"__meta_ecs_service":                 model.LabelValue("ec2-awsvpc-service"),
							"__meta_ecs_service_arn":             model.LabelValue("arn:aws:ecs:us-west-2:123456789012:service/ec2-awsvpc-cluster/ec2-awsvpc-service"),
							"__meta_ecs_service_status":          model.LabelValue("ACTIVE"),
							"__meta_ecs_task_group":              model.LabelValue("service:ec2-awsvpc-service"),
							"__meta_ecs_task_arn":                model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/ec2-awsvpc-cluster/task-ec2-awsvpc"),
							"__meta_ecs_task_definition":         model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task-definition/ec2-awsvpc-task:1"),
							"__meta_ecs_region":                  model.LabelValue("us-west-2"),
							"__meta_ecs_availability_zone":       model.LabelValue("us-west-2c"),
							"__meta_ecs_ip_address":              model.LabelValue("10.0.3.200"),
							"__meta_ecs_subnet_id":               model.LabelValue("subnet-99999"),
							"__meta_ecs_launch_type":             model.LabelValue("EC2"),
							"__meta_ecs_desired_status":          model.LabelValue("RUNNING"),
							"__meta_ecs_last_status":             model.LabelValue("RUNNING"),
							"__meta_ecs_health_status":           model.LabelValue("HEALTHY"),
							"__meta_ecs_network_mode":            model.LabelValue("awsvpc"),
							"__meta_ecs_container_instance_arn":  model.LabelValue("arn:aws:ecs:us-west-2:123456789012:container-instance/ec2-awsvpc-cluster/def456"),
							"__meta_ecs_ec2_instance_id":         model.LabelValue("i-ec2awsvpcinstance"),
							"__meta_ecs_ec2_instance_type":       model.LabelValue("c5.2xlarge"),
							"__meta_ecs_ec2_instance_private_ip": model.LabelValue("10.0.9.99"),
							"__meta_ecs_ec2_instance_public_ip":  model.LabelValue("54.3.4.5"),
							"__meta_ecs_public_ip":               model.LabelValue("52.3.4.5"),
							"__meta_ecs_tag_ec2_Name":            model.LabelValue("ec2-awsvpc-host"),
							"__meta_ecs_tag_ec2_Owner":           model.LabelValue("team-a"),
						},
					},
				},
			},
		},
		{
			// Every pointer blanked here is optional in the ECS API and was
			// dereferenced without a nil check. A task that has not been placed
			// yet has no AvailabilityZone, and an attachment detail is a
			// KeyValuePair whose Name and Value are both optional, so a single
			// absent field panicked the whole refresh instead of degrading the
			// one target.
			name: "TaskWithNilOptionalFields",
			ecsData: &ecsDataStore{
				region: "us-west-2",
				clusters: []ecsTypes.Cluster{
					{
						ClusterName: strptr("nil-cluster"),
						ClusterArn:  strptr("arn:aws:ecs:us-west-2:123456789012:cluster/nil-cluster"),
						Status:      strptr("ACTIVE"),
					},
				},
				tasks: []ecsTypes.Task{
					{
						TaskArn:           strptr("arn:aws:ecs:us-west-2:123456789012:task/nil-cluster/task-nil"),
						ClusterArn:        strptr("arn:aws:ecs:us-west-2:123456789012:cluster/nil-cluster"),
						TaskDefinitionArn: strptr("arn:aws:ecs:us-west-2:123456789012:task-definition/nil-task:1"),
						LaunchType:        ecsTypes.LaunchTypeFargate,
						// Group, LastStatus, DesiredStatus and AvailabilityZone
						// are all absent.
						Attachments: []ecsTypes.Attachment{
							{
								Type: strptr("ElasticNetworkInterface"),
								Details: []ecsTypes.KeyValuePair{
									// A detail with no Name at all.
									{},
									// A known key whose Value is absent.
									{Name: strptr("subnetId")},
									{Name: strptr("privateIPv4Address"), Value: strptr("10.0.4.10")},
								},
							},
						},
					},
				},
			},
			expected: []*targetgroup.Group{
				{
					Source: "arn:aws:ecs:us-west-2:123456789012:cluster/nil-cluster",
					Targets: []model.LabelSet{
						{
							model.AddressLabel:       model.LabelValue("10.0.4.10:80"),
							"__meta_ecs_cluster":     model.LabelValue("nil-cluster"),
							"__meta_ecs_cluster_arn": model.LabelValue("arn:aws:ecs:us-west-2:123456789012:cluster/nil-cluster"),
							"__meta_ecs_task_arn":    model.LabelValue("arn:aws:ecs:us-west-2:123456789012:task/nil-cluster/task-nil"),
							"__meta_ecs_task_definition": model.LabelValue(
								"arn:aws:ecs:us-west-2:123456789012:task-definition/nil-task:1",
							),
							"__meta_ecs_region":        model.LabelValue("us-west-2"),
							"__meta_ecs_ip_address":    model.LabelValue("10.0.4.10"),
							"__meta_ecs_launch_type":   model.LabelValue("FARGATE"),
							"__meta_ecs_health_status": model.LabelValue(""),
							"__meta_ecs_network_mode":  model.LabelValue("awsvpc"),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ecsClient := newMockECSClient(tt.ecsData)
			ec2Client := newMockECSEC2Client(tt.ecsData.ec2Instances, tt.ecsData.eniPublicIPs)

			d := &ECSDiscovery{
				ecs: ecsClient,
				ec2: ec2Client,
				cfg: &ECSSDConfig{
					Region:             tt.ecsData.region,
					Port:               80,
					RequestConcurrency: 1,
				},
				region: tt.ecsData.region,
				// NewECSDiscovery substitutes a no-op logger when none is
				// supplied; construct the same thing here so the debug paths
				// are exercised rather than panicking on a nil logger.
				logger: promslog.NewNopLogger(),
			}

			groups, err := d.refresh(ctx)
			require.NoError(t, err)
			if tt.name == "MixedNetworkingModes" {
				// Use ElementsMatch for tests with multiple tasks as goroutines can affect order
				require.Len(t, groups, len(tt.expected))
				require.Equal(t, tt.expected[0].Source, groups[0].Source)
				require.ElementsMatch(t, tt.expected[0].Targets, groups[0].Targets)
			} else {
				require.Equal(t, tt.expected, groups)
			}
		})
	}
}

func ecsRefreshTestData() *ecsDataStore {
	const (
		clusterARN           = "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"
		otherClusterARN      = "arn:aws:ecs:us-west-2:123456789012:cluster/other-cluster"
		containerInstanceARN = "arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/instance-1"
	)

	return &ecsDataStore{
		region: "us-west-2",
		clusters: []ecsTypes.Cluster{
			{ClusterArn: strptr(clusterARN), ClusterName: strptr("test-cluster")},
			{ClusterArn: strptr(otherClusterARN), ClusterName: strptr("other-cluster")},
		},
		services: []ecsTypes.Service{
			{
				ClusterArn:  strptr(clusterARN),
				ServiceArn:  strptr("arn:aws:ecs:us-west-2:123456789012:service/test-cluster/web"),
				ServiceName: strptr("web"),
			},
		},
		tasks: []ecsTypes.Task{
			{
				ClusterArn:           strptr(clusterARN),
				TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/test-cluster/task-1"),
				ContainerInstanceArn: strptr(containerInstanceARN),
				LaunchType:           ecsTypes.LaunchTypeEc2,
				HealthStatus:         ecsTypes.HealthStatusHealthy,
				Group:                strptr("service:web"),
				Attachments: []ecsTypes.Attachment{
					{
						Type: strptr("ElasticNetworkInterface"),
						Details: []ecsTypes.KeyValuePair{
							{Name: strptr("privateIPv4Address"), Value: strptr("10.0.1.10")},
							{Name: strptr("networkInterfaceId"), Value: strptr("eni-1")},
						},
					},
				},
			},
			{
				ClusterArn:           strptr(otherClusterARN),
				TaskArn:              strptr("arn:aws:ecs:us-west-2:123456789012:task/other-cluster/task-2"),
				ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/other-cluster/instance-2"),
				LaunchType:           ecsTypes.LaunchTypeEc2,
				HealthStatus:         ecsTypes.HealthStatusHealthy,
			},
		},
		containerInstances: []ecsTypes.ContainerInstance{
			{ContainerInstanceArn: strptr(containerInstanceARN), Ec2InstanceId: strptr("i-1")},
			{
				ContainerInstanceArn: strptr("arn:aws:ecs:us-west-2:123456789012:container-instance/other-cluster/instance-2"),
				Ec2InstanceId:        strptr("i-2"),
			},
		},
		ec2Instances: map[string]ec2InstanceInfo{
			"i-1": {privateIP: "10.0.1.10"},
			"i-2": {privateIP: "10.0.2.10"},
		},
		eniPublicIPs: map[string]string{"eni-1": "52.1.2.3"},
	}
}

func TestECSDiscoveryRefreshErrors(t *testing.T) {
	t.Parallel()

	const (
		clusterARN           = "arn:aws:ecs:us-west-2:123456789012:cluster/test-cluster"
		otherClusterARN      = "arn:aws:ecs:us-west-2:123456789012:cluster/other-cluster"
		containerInstanceARN = "arn:aws:ecs:us-west-2:123456789012:container-instance/test-cluster/instance-1"
	)

	for _, clusterCount := range []int{1, 2} {
		for _, tc := range []struct {
			api             string
			resourceFailure bool
		}{
			{api: "DescribeClusters"},
			{api: "ListServices"},
			{api: "ListTasks"},
			{api: "DescribeServices"},
			{api: "DescribeTasks"},
			{api: "DescribeContainerInstances"},
			{api: "DescribeNetworkInterfaces"},
			{api: "DescribeInstances"},
			{api: "DescribeClusters", resourceFailure: true},
			{api: "DescribeServices", resourceFailure: true},
			{api: "DescribeTasks", resourceFailure: true},
			{api: "DescribeContainerInstances", resourceFailure: true},
		} {
			name := fmt.Sprintf("%dClusters/%s", clusterCount, tc.api)
			if tc.resourceFailure {
				name += "/ResourceFailure"
			}
			t.Run(name, func(t *testing.T) {
				data := ecsRefreshTestData()
				data.clusters = data.clusters[:clusterCount]
				data.tasks = data.tasks[:clusterCount]
				ecsClient := newMockECSClient(data)
				ec2Client := newMockECSEC2Client(data.ec2Instances, data.eniPublicIPs)
				d := &ECSDiscovery{
					ecs:    ecsClient,
					ec2:    ec2Client,
					cfg:    &ECSSDConfig{Region: data.region, Port: 80, RequestConcurrency: 2},
					region: data.region,
					logger: promslog.NewNopLogger(),
				}

				groups, err := d.refresh(t.Context())
				require.NoError(t, err)
				require.Len(t, groups, clusterCount)
				expected := groups

				refreshErr := errors.New("temporary " + tc.api + " failure")
				apiErrors := map[string]error{}
				if tc.resourceFailure {
					ecsClient.apiFailures = map[string][]ecsTypes.Failure{
						tc.api: {{Arn: strptr(clusterARN), Reason: strptr("ACCESS_DENIED"), Detail: strptr(refreshErr.Error())}},
					}
				} else {
					apiErrors[tc.api] = refreshErr
				}
				ecsClient.apiErrors = apiErrors
				ecsClient.errorCluster = clusterARN
				ec2Client.apiErrors = apiErrors
				ec2Client.errorInstance = "i-1"

				startup := &ECSDiscovery{
					ecs: ecsClient, ec2: ec2Client, cfg: d.cfg, region: d.region, logger: d.logger,
				}
				groups, err = startup.refresh(t.Context())
				if clusterCount == 1 {
					require.Error(t, err)
					require.Nil(t, groups)
				} else {
					require.NoError(t, err)
					require.Len(t, groups, 1)
					require.Equal(t, otherClusterARN, groups[0].Source)
				}

				for round := range 3 {
					info := ec2Client.ec2Instances["i-2"]
					info.privateIP = fmt.Sprintf("10.0.2.%d", 20+round)
					ec2Client.ec2Instances["i-2"] = info
					groups, err = d.refresh(t.Context())
					if clusterCount == 1 {
						if tc.resourceFailure {
							require.ErrorContains(t, err, refreshErr.Error())
						} else {
							require.ErrorIs(t, err, refreshErr)
						}
						require.Nil(t, groups)
					} else {
						require.NoError(t, err, "a failed cluster must not block healthy cluster updates")
						require.Len(t, groups, 1)
						require.Equal(t, otherClusterARN, groups[0].Source)
						require.Len(t, groups[0].Targets, 1)
						require.Equal(t, model.LabelValue(info.privateIP+":80"), groups[0].Targets[0][model.AddressLabel])
					}
				}

				if clusterCount == 2 {
					ecsClient.ecsData.tasks = ecsClient.ecsData.tasks[:1]
					groups, err = d.refresh(t.Context())
					require.NoError(t, err)
					require.Equal(t, []*targetgroup.Group{{Source: otherClusterARN}}, groups)

					ecsClient.ecsData.clusters = ecsClient.ecsData.clusters[:1]
					groups, err = d.refresh(t.Context())
					require.NoError(t, err)
					require.Equal(t, []*targetgroup.Group{{Source: otherClusterARN}}, groups)
				}

				clear(apiErrors)
				clear(ecsClient.apiFailures)
				ecsClient.ecsData.clusters = data.clusters
				ecsClient.ecsData.tasks = data.tasks
				info := ec2Client.ec2Instances["i-2"]
				info.privateIP = "10.0.2.10"
				ec2Client.ec2Instances["i-2"] = info
				groups, err = d.refresh(t.Context())
				require.NoError(t, err)
				require.ElementsMatch(t, expected, groups)

				ecsClient.ecsData.tasks = nil
				groups, err = d.refresh(t.Context())
				require.NoError(t, err)
				require.Len(t, groups, clusterCount)
				for _, group := range groups {
					require.Empty(t, group.Targets)
				}
			})
		}
	}
}

func TestECSDiscoveryRefreshClusterLifecycle(t *testing.T) {
	t.Parallel()
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprintf("ConfiguredClusters=%t", configured), func(t *testing.T) {
			data := ecsRefreshTestData()
			ecsClient := newMockECSClient(data)
			d := &ECSDiscovery{
				ecs:    ecsClient,
				ec2:    newMockECSEC2Client(data.ec2Instances, data.eniPublicIPs),
				cfg:    &ECSSDConfig{Region: data.region, Port: 80, RequestConcurrency: 2},
				region: data.region, logger: promslog.NewNopLogger(),
			}
			if configured {
				for _, cluster := range data.clusters {
					d.cfg.Clusters = append(d.cfg.Clusters, *cluster.ClusterArn)
				}
			}
			groups, err := d.refresh(t.Context())
			require.NoError(t, err)
			require.Len(t, groups, 2)

			if !configured {
				listErr := errors.New("could not list clusters")
				ecsClient.apiErrors = map[string]error{"ListClusters": listErr}
				groups, err = d.refresh(t.Context())
				require.ErrorIs(t, err, listErr)
				require.Nil(t, groups)
				clear(ecsClient.apiErrors)
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			groups, err = d.refresh(ctx)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, groups)

			firstCluster := *data.clusters[0].ClusterArn
			ecsClient.errorCluster = firstCluster
			ecsClient.apiErrors = map[string]error{"ListTasks": &ecsTypes.ClusterNotFoundException{Message: strptr("cluster deleted")}}
			groups, err = d.refresh(t.Context())
			require.NoError(t, err)
			require.Contains(t, groups, &targetgroup.Group{Source: firstCluster})
			clear(ecsClient.apiErrors)

			ecsClient.ecsData.clusters = data.clusters[1:]
			ecsClient.ecsData.tasks = data.tasks[1:]
			groups, err = d.refresh(t.Context())
			require.NoError(t, err)
			require.Len(t, groups, 2)
			require.Contains(t, groups, &targetgroup.Group{Source: firstCluster})

			ecsClient.ecsData.clusters = nil
			ecsClient.ecsData.tasks = nil
			groups, err = d.refresh(t.Context())
			require.NoError(t, err)
			require.Contains(t, groups, &targetgroup.Group{Source: *data.clusters[1].ClusterArn})
			for _, group := range groups {
				require.Empty(t, group.Targets)
			}
			if !configured {
				groups, err = d.refresh(t.Context())
				require.NoError(t, err)
				require.Empty(t, groups)
			}
		})
	}
}

func TestECSDiscoveryManagerPreservesFailedClusters(t *testing.T) {
	t.Parallel()
	for _, failedOnStartup := range []bool{false, true} {
		t.Run(fmt.Sprintf("FailureOnStartup=%t", failedOnStartup), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				data := ecsRefreshTestData()
				ecsClient := newMockECSClient(data)
				ec2Client := newMockECSEC2Client(data.ec2Instances, data.eniPublicIPs)
				ecsClient.errorCluster = *data.clusters[0].ClusterArn
				apiErrors := map[string]error{}
				ecsClient.apiErrors = apiErrors
				if failedOnStartup {
					apiErrors["DescribeServices"] = errors.New("access denied")
				}
				reg := prometheus.NewRegistry()
				rmi := discovery.NewRefreshMetrics(reg)
				require.NoError(t, rmi.Register())
				defer rmi.Unregister()
				d := &ECSDiscovery{
					ecs: ecsClient, ec2: ec2Client,
					cfg:    &ECSSDConfig{Region: data.region, Port: 80, RequestConcurrency: 2},
					region: data.region, logger: promslog.NewNopLogger(),
				}
				changes := make(chan func(), 1)
				changes <- nil
				d.Discovery = refresh.NewDiscovery(refresh.Options{
					Mech: "ecs", SetName: "ecs", Interval: time.Second,
					RefreshF: func(ctx context.Context) ([]*targetgroup.Group, error) {
						select {
						case change := <-changes:
							if change != nil {
								change()
							}
							return d.refresh(ctx)
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
					MetricsInstantiator: rmi,
				})
				manager := discovery.NewManager(ctx, nil, reg, &discovery.SDMetrics{RefreshManager: rmi}, discovery.Updatert(10*time.Millisecond))
				done := make(chan error, 1)
				go func() { done <- manager.Run() }()
				defer func() {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}()
				manager.StartCustomProvider(ctx, "ecs", d)

				addresses := func(groups []*targetgroup.Group) []model.LabelValue {
					var result []model.LabelValue
					for _, group := range groups {
						for _, target := range group.Targets {
							result = append(result, target[model.AddressLabel])
						}
					}
					return result
				}
				expected := []model.LabelValue{"10.0.2.10:80"}
				if !failedOnStartup {
					expected = append(expected, "10.0.1.10:80")
				}
				updates := <-manager.SyncCh()
				require.ElementsMatch(t, expected, addresses(updates["ecs"]))

				for round := range 3 {
					ip := fmt.Sprintf("10.0.2.%d", 20+round)
					changes <- func() {
						apiErrors["DescribeServices"] = errors.New("access denied")
						info := ec2Client.ec2Instances["i-2"]
						info.privateIP = ip
						ec2Client.ec2Instances["i-2"] = info
					}
					expected[0] = model.LabelValue(ip + ":80")
					updates = <-manager.SyncCh()
					require.ElementsMatch(t, expected, addresses(updates["ecs"]))
				}

				changes <- func() { clear(apiErrors) }
				updates = <-manager.SyncCh()
				require.ElementsMatch(t, []model.LabelValue{"10.0.1.10:80", "10.0.2.22:80"}, addresses(updates["ecs"]))

				changes <- func() {
					ecsClient.ecsData.clusters = nil
					ecsClient.ecsData.tasks = nil
				}
				updates = <-manager.SyncCh()
				require.Contains(t, updates, "ecs")
				require.Empty(t, updates["ecs"])
			})
		})
	}
}

// ECS client mock.
type mockECSClient struct {
	ecsData      ecsDataStore
	apiErrors    map[string]error
	apiFailures  map[string][]ecsTypes.Failure
	errorCluster string
}

func newMockECSClient(ecsData *ecsDataStore) *mockECSClient {
	client := mockECSClient{
		ecsData: *ecsData,
	}
	return &client
}

func (m *mockECSClient) ListClusters(ctx context.Context, _ *ecs.ListClustersInput, _ ...func(*ecs.Options)) (*ecs.ListClustersOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["ListClusters"]; err != nil {
		return nil, err
	}
	clusterArns := make([]string, 0, len(m.ecsData.clusters))
	for _, cluster := range m.ecsData.clusters {
		clusterArns = append(clusterArns, *cluster.ClusterArn)
	}

	return &ecs.ListClustersOutput{
		ClusterArns: clusterArns,
	}, nil
}

func (m *mockECSClient) DescribeClusters(ctx context.Context, input *ecs.DescribeClustersInput, _ ...func(*ecs.Options)) (*ecs.DescribeClustersOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeClusters"]; err != nil && slices.Contains(input.Clusters, m.errorCluster) {
		return nil, err
	}
	var clusters []ecsTypes.Cluster
	var failures []ecsTypes.Failure
	for _, clusterArn := range input.Clusters {
		if len(m.apiFailures["DescribeClusters"]) > 0 && clusterArn == m.errorCluster {
			failures = append(failures, m.apiFailures["DescribeClusters"]...)
			continue
		}
		found := false
		for _, cluster := range m.ecsData.clusters {
			if *cluster.ClusterArn == clusterArn {
				clusters = append(clusters, cluster)
				found = true
				break
			}
		}
		if !found {
			failures = append(failures, ecsTypes.Failure{Arn: strptr(clusterArn), Reason: strptr("MISSING")})
		}
	}

	return &ecs.DescribeClustersOutput{
		Clusters: clusters,
		Failures: failures,
	}, nil
}

func (m *mockECSClient) ListServices(ctx context.Context, input *ecs.ListServicesInput, _ ...func(*ecs.Options)) (*ecs.ListServicesOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["ListServices"]; err != nil && *input.Cluster == m.errorCluster {
		return nil, err
	}
	var serviceArns []string
	for _, service := range m.ecsData.services {
		if *service.ClusterArn == *input.Cluster {
			serviceArns = append(serviceArns, *service.ServiceArn)
		}
	}

	return &ecs.ListServicesOutput{
		ServiceArns: serviceArns,
	}, nil
}

func (m *mockECSClient) DescribeServices(ctx context.Context, input *ecs.DescribeServicesInput, _ ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeServices"]; err != nil && *input.Cluster == m.errorCluster {
		return nil, err
	}
	if failures := m.apiFailures["DescribeServices"]; len(failures) > 0 && *input.Cluster == m.errorCluster {
		return &ecs.DescribeServicesOutput{Failures: failures}, nil
	}
	var services []ecsTypes.Service
	for _, serviceArn := range input.Services {
		for _, service := range m.ecsData.services {
			if *service.ServiceArn == serviceArn && *service.ClusterArn == *input.Cluster {
				services = append(services, service)
				break
			}
		}
	}

	return &ecs.DescribeServicesOutput{
		Services: services,
	}, nil
}

func (m *mockECSClient) ListTasks(ctx context.Context, input *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["ListTasks"]; err != nil && *input.Cluster == m.errorCluster {
		return nil, err
	}
	var taskArns []string
	for _, task := range m.ecsData.tasks {
		if *task.ClusterArn == *input.Cluster {
			// If ServiceName is specified, filter by service
			if input.ServiceName != nil {
				expectedGroup := "service:" + *input.ServiceName
				if task.Group != nil && *task.Group == expectedGroup {
					taskArns = append(taskArns, *task.TaskArn)
				}
			} else {
				taskArns = append(taskArns, *task.TaskArn)
			}
		}
	}

	return &ecs.ListTasksOutput{
		TaskArns: taskArns,
	}, nil
}

func (m *mockECSClient) DescribeTasks(ctx context.Context, input *ecs.DescribeTasksInput, _ ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeTasks"]; err != nil && *input.Cluster == m.errorCluster {
		return nil, err
	}
	if failures := m.apiFailures["DescribeTasks"]; len(failures) > 0 && *input.Cluster == m.errorCluster {
		return &ecs.DescribeTasksOutput{Failures: failures}, nil
	}
	var tasks []ecsTypes.Task
	for _, taskArn := range input.Tasks {
		for _, task := range m.ecsData.tasks {
			if *task.TaskArn == taskArn && *task.ClusterArn == *input.Cluster {
				tasks = append(tasks, task)
				break
			}
		}
	}

	return &ecs.DescribeTasksOutput{
		Tasks: tasks,
	}, nil
}

func (m *mockECSClient) DescribeContainerInstances(ctx context.Context, input *ecs.DescribeContainerInstancesInput, _ ...func(*ecs.Options)) (*ecs.DescribeContainerInstancesOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeContainerInstances"]; err != nil && *input.Cluster == m.errorCluster {
		return nil, err
	}
	if failures := m.apiFailures["DescribeContainerInstances"]; len(failures) > 0 && *input.Cluster == m.errorCluster {
		return &ecs.DescribeContainerInstancesOutput{Failures: failures}, nil
	}
	var containerInstances []ecsTypes.ContainerInstance
	for _, ciArn := range input.ContainerInstances {
		for _, ci := range m.ecsData.containerInstances {
			if *ci.ContainerInstanceArn == ciArn {
				containerInstances = append(containerInstances, ci)
				break
			}
		}
	}

	return &ecs.DescribeContainerInstancesOutput{
		ContainerInstances: containerInstances,
	}, nil
}

// Mock EC2 client wrapper for ECS tests.
type mockECSEC2Client struct {
	ec2Instances  map[string]ec2InstanceInfo
	eniPublicIPs  map[string]string
	apiErrors     map[string]error
	errorInstance string
}

func newMockECSEC2Client(ec2Instances map[string]ec2InstanceInfo, eniPublicIPs map[string]string) *mockECSEC2Client {
	return &mockECSEC2Client{
		ec2Instances: ec2Instances,
		eniPublicIPs: eniPublicIPs,
	}
}

func (m *mockECSEC2Client) DescribeInstances(ctx context.Context, input *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeInstances"]; err != nil && slices.Contains(input.InstanceIds, m.errorInstance) {
		return nil, err
	}
	var reservations []ec2Types.Reservation

	for _, instanceID := range input.InstanceIds {
		info, ok := m.ec2Instances[instanceID]
		if !ok {
			continue
		}
		instance := ec2Types.Instance{
			InstanceId:       &instanceID,
			PrivateIpAddress: &info.privateIP,
		}
		if info.publicIP != "" {
			instance.PublicIpAddress = &info.publicIP
		}
		if info.subnetID != "" {
			instance.SubnetId = &info.subnetID
		}
		if info.instanceType != "" {
			instance.InstanceType = ec2Types.InstanceType(info.instanceType)
		}
		// Add tags
		for tagKey, tagValue := range info.tags {
			instance.Tags = append(instance.Tags, ec2Types.Tag{
				Key:   &tagKey,
				Value: &tagValue,
			})
		}
		reservation := ec2Types.Reservation{
			Instances: []ec2Types.Instance{instance},
		}
		reservations = append(reservations, reservation)
	}

	return &ec2.DescribeInstancesOutput{
		Reservations: reservations,
	}, nil
}

func (m *mockECSEC2Client) DescribeNetworkInterfaces(ctx context.Context, input *ec2.DescribeNetworkInterfacesInput, _ ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.apiErrors["DescribeNetworkInterfaces"]; err != nil {
		return nil, err
	}
	var networkInterfaces []ec2Types.NetworkInterface

	for _, eniID := range input.NetworkInterfaceIds {
		if publicIP, ok := m.eniPublicIPs[eniID]; ok {
			eni := ec2Types.NetworkInterface{
				NetworkInterfaceId: &eniID,
			}
			if publicIP != "" {
				eni.Association = &ec2Types.NetworkInterfaceAssociation{
					PublicIp: &publicIP,
				}
			}
			networkInterfaces = append(networkInterfaces, eni)
		}
	}

	return &ec2.DescribeNetworkInterfacesOutput{
		NetworkInterfaces: networkInterfaces,
	}, nil
}
