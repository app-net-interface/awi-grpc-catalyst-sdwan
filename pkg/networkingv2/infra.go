package networkingv2

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflection "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

const cloudService = "infra.CloudProviderService"

// The v1 controller imports an older Infra Guard SDK with different request
// field numbers. Resolve the current wire descriptors without registering
// them globally alongside those SDK descriptors.
type infraClient struct {
	connection grpc.ClientConnInterface
	mu         sync.Mutex
	methods    map[string]inventoryMethod
}

type inventoryMethod struct {
	method protoreflect.MethodDescriptor
	rows   protoreflect.FieldDescriptor
	err    protoreflect.FieldDescriptor
}

func (c *infraClient) method(ctx context.Context, name string) (inventoryMethod, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.methods == nil {
		methods, err := c.loadMethods(ctx)
		if err != nil {
			return inventoryMethod{}, err
		}
		c.methods = methods
	}
	return c.methods[name], nil
}

func (c *infraClient) loadMethods(ctx context.Context) (map[string]inventoryMethod, error) {
	stream, err := reflection.NewServerReflectionClient(c.connection).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.CloseSend()
	err = stream.Send(&reflection.ServerReflectionRequest{MessageRequest: &reflection.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: cloudService}})
	if err != nil {
		return nil, err
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	files := &descriptorpb.FileDescriptorSet{}
	for _, data := range response.GetFileDescriptorResponse().GetFileDescriptorProto() {
		file := &descriptorpb.FileDescriptorProto{}
		if err := proto.Unmarshal(data, file); err != nil {
			return nil, err
		}
		files.File = append(files.File, file)
	}
	registry, err := protodesc.NewFiles(files)
	if err != nil {
		return nil, err
	}
	descriptor, err := registry.FindDescriptorByName(cloudService)
	if err != nil {
		return nil, err
	}
	service, ok := descriptor.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s is not a service", cloudService)
	}
	vpcs, err := validateMethod(service, "ListVPC", "vpcs", []string{"id", "name", "provider", "account_id", "region", "ipv4_cidr", "ipv6_cidr"}, true)
	if err != nil {
		return nil, err
	}
	subnets, err := validateMethod(service, "ListSubnets", "subnets", []string{"provider", "account_id", "vpc_id", "cidr_block", "id", "name"}, true)
	if err != nil {
		return nil, err
	}
	instances, err := validateMethod(service, "ListInstances", "instances", []string{"provider", "account_id", "vpcId", "id", "name", "zone"}, true)
	if err != nil {
		return nil, err
	}
	if !hasStrings(instances.method.Input(), []string{"vpc_id"}) {
		return nil, fmt.Errorf("ListInstances must accept vpc_id")
	}
	return map[string]inventoryMethod{"ListVPC": vpcs, "ListSubnets": subnets, "ListInstances": instances}, nil
}

func validateMethod(service protoreflect.ServiceDescriptor, name, rowName protoreflect.Name, scalarFields []string, labels bool) (inventoryMethod, error) {
	method := service.Methods().ByName(name)
	if method == nil || method.IsStreamingClient() || method.IsStreamingServer() {
		return inventoryMethod{}, fmt.Errorf("missing unary inventory method %s", name)
	}
	if !hasStrings(method.Input(), []string{"provider", "account_id", "region"}) {
		return inventoryMethod{}, fmt.Errorf("%s must accept provider, account_id and region", name)
	}
	rows := method.Output().Fields().ByName(rowName)
	failure := method.Output().Fields().ByName("err")
	if rows == nil || !rows.IsList() || rows.Kind() != protoreflect.MessageKind || !hasStrings(rows.Message(), scalarFields) ||
		failure == nil || failure.IsList() || failure.Kind() != protoreflect.MessageKind {
		return inventoryMethod{}, fmt.Errorf("incompatible %s inventory response", name)
	}
	if labels {
		field := rows.Message().Fields().ByName("labels")
		if field == nil || !field.IsMap() || field.MapKey().Kind() != protoreflect.StringKind || field.MapValue().Kind() != protoreflect.StringKind {
			return inventoryMethod{}, fmt.Errorf("%s requires string labels", name)
		}
	}
	return inventoryMethod{method: method, rows: rows, err: failure}, nil
}

func hasStrings(message protoreflect.MessageDescriptor, fields []string) bool {
	for _, name := range fields {
		field := message.Fields().ByName(protoreflect.Name(name))
		if field == nil || field.IsList() || field.Kind() != protoreflect.StringKind {
			return false
		}
	}
	return true
}

func (c *infraClient) list(ctx context.Context, name string, scope authority, vpcID string) (protoreflect.List, error) {
	method, err := c.method(ctx, name)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not resolve the Infra Guard inventory contract")
	}
	input := dynamicpb.NewMessage(method.method.Input())
	input.Set(input.Descriptor().Fields().ByName("provider"), protoreflect.ValueOfString(scope.Provider))
	input.Set(input.Descriptor().Fields().ByName("account_id"), protoreflect.ValueOfString(scope.AccountID))
	// Global GCP VPCs are listed by project. Infra Guard's direct GCP
	// client requires the region filter to be empty.
	if name == "ListVPC" && scope.Provider != "gcp" {
		input.Set(input.Descriptor().Fields().ByName("region"), protoreflect.ValueOfString(scope.Region))
	}
	if vpcID != "" {
		input.Set(input.Descriptor().Fields().ByName("vpc_id"), protoreflect.ValueOfString(vpcID))
	}
	output := dynamicpb.NewMessage(method.method.Output())
	if err := c.connection.Invoke(ctx, "/"+cloudService+"/"+name, input, output); err != nil {
		return nil, status.Errorf(codes.Unavailable, "Infra Guard %s read failed", name)
	}
	if output.Has(method.err) {
		return nil, status.Errorf(codes.Unavailable, "Infra Guard %s returned an inventory error", name)
	}
	return output.Get(method.rows).List(), nil
}

func stringField(row protoreflect.Message, name protoreflect.Name) string {
	return row.Get(row.Descriptor().Fields().ByName(name)).String()
}

func labelFields(row protoreflect.Message) map[string]string {
	labels := make(map[string]string)
	row.Get(row.Descriptor().Fields().ByName("labels")).Map().Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		labels[key.String()] = value.String()
		return true
	})
	return labels
}
